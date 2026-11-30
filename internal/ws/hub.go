// SPDX-License-Identifier: AGPL-3.0-or-later

// Hub manages active WebSocket clients, subscription routing, ring-buffer
// replay, and per-client backpressure for the /api/v1/ws endpoint.
//
// # Lifecycle
//
//  1. When a WebSocket connection is established the read loop calls
//     [Hub.Register] to create a [hubClient] and obtain a send channel.
//     A per-connection send goroutine reads from that channel and writes
//     frames to the wire.
//
//  2. When the client sends a TypeSubscribe message the read loop calls
//     [Hub.Subscribe].  The hub adds the client to the subject's fan-out set
//     replays the subject's ring buffer into the client's send channel
//     before returning: every buffered envelope when SinceSeq is 0, otherwise
//     those after SinceSeq.
//
//  3. When the scheduler processes a NATS message it calls one of the
//     Notify* methods ([Notifier] implementation):
//       a. Build a TypePush [Envelope] with the subject-specific payload.
//       b. Assign the next hub-wide sequence number.
//       c. Store the envelope in the subject's ring buffer, creating the ring
//          on the subject's first push. A ring with no subscribers and no
//          write for ringIdleTTL is evicted by a sweep that fanout runs at
//          most once per ringSweepEvery.
//       d. Fan out to every client subscribed to that subject; if the client's
//          send buffer is full the message is dropped (per-client backpressure).
//
//  4. [Hub.Deregister] removes the client from all subscriptions and closes its
//     send channel so the send goroutine exits cleanly.
//
// # Sequence numbers
//
// Hub assigns every TypePush envelope the next value of one hub-wide counter,
// shared by all subjects and connections, so a subject's seqs strictly
// increase but are not consecutive. The counter starts at the server clock in
// Unix microseconds, so seqs keep increasing across a server restart. Clients
// pass the Seq of the last received push as a SinceSeq cursor when
// reconnecting and receive any missed events still in the ring buffer.
//
// # Subjects
//
// Five subscription subjects are supported:
//
//	"jobs"              — aggregate job-summary events
//	"jobs/{id}/tasks"   — per-job task-level updates
//	"workers"           — worker status events
//	"tasks/{id}/logs"   — live task log chunks
//	"diagnostics"       — diagnostic log records from the server and workers

package ws

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ringBufSize is the maximum number of push envelopes retained per subject
// for SinceSeq replay on reconnect.
const ringBufSize = 256

const (
	// ringIdleTTL is how long a ring with no subscribers is kept after its
	// last write. It covers the web log viewer's gap between fetching a
	// task's logs over REST and subscribing, and the Python SDK's reconnect
	// backoff (about two minutes at worst), so both still replay what they
	// missed. Without eviction every subject ever published keeps its ring
	// for the life of the process: one per task's logs.
	ringIdleTTL = 5 * time.Minute

	// ringSweepEvery is the minimum time between two sweeps for idle rings.
	ringSweepEvery = 1 * time.Minute
)

// noReplaySeq is the since_seq that subscribes without replaying anything:
// every buffered seq is below it.
const noReplaySeq = ^uint64(0)

// clientSendBuf is the send channel buffer size per client.  If this many
// envelopes are queued and the client has not drained them, new pushes are
// dropped for that client.
const clientSendBuf = 64

// ── Push payload types ────────────────────────────────────────────────────────

// JobSummaryPush is the TypePush payload for [SubjectJobs] subscriptions.
//
// The same payload type carries two kinds of event on the jobs subject,
// distinguished by TaskID:
//   - Job-status changes (from NotifyJob) leave TaskID empty; Status is the job
//     status.
//   - Task-status changes (from NotifyTask) set TaskID; Status is the task
//     status. List subscribers use TaskID to apply task-count deltas to the
//     parent job row instead of treating it as a job-status change.
type JobSummaryPush struct {
	JobID      string `json:"job_id"`
	TaskID     string `json:"task_id,omitempty"`
	Name       string `json:"name,omitempty"`
	Owner      string `json:"owner,omitempty"`
	QueueID    string `json:"queue_id,omitempty"`
	Status     string `json:"status"`
	Progress   *int   `json:"progress,omitempty"`
	StatusText string `json:"status_text,omitempty"`
	// Change is [JobEvent.Change]; omitted for a status change.
	Change    string    `json:"change,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskUpdatePush is the TypePush payload for "jobs/{id}/tasks" subscriptions.
type TaskUpdatePush struct {
	JobID               string    `json:"job_id"`
	TaskID              string    `json:"task_id"`
	Name                string    `json:"name,omitempty"`
	Status              string    `json:"status"`
	WorkerID            string    `json:"worker_id,omitempty"`
	UnschedulableReason string    `json:"unschedulable_reason,omitempty"`
	Progress            *int      `json:"progress,omitempty"`
	StatusText          string    `json:"status_text,omitempty"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// WorkerStatusPush is the TypePush payload for [SubjectWorkers] subscriptions.
//
// Its field set and order must mirror [WorkerEvent] exactly: the hub builds the
// push via the direct struct conversion WorkerStatusPush(e) (see buildEnvelope
// call in NotifyWorker). Adding or reordering a field here without doing the
// same in WorkerEvent breaks that conversion at compile time.
type WorkerStatusPush struct {
	WorkerID string `json:"worker_id"`
	Name     string `json:"name,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	FarmID   string `json:"farm_id,omitempty"`
	Status   string `json:"status"`
}

// TaskLogPush is the TypePush payload for "tasks/{id}/logs" subscriptions.
type TaskLogPush struct {
	TaskID    string    `json:"task_id"`
	AttemptID string    `json:"attempt_id,omitempty"`
	SeqNum    int64     `json:"seq_num"`
	Stream    string    `json:"stream"`
	Data      string    `json:"data"`
	At        time.Time `json:"at"`
}

// DiagnosticsPush is the TypePush payload for [SubjectDiagnostics] subscriptions.
type DiagnosticsPush struct {
	Component string            `json:"component"`
	Level     string            `json:"level"`
	Msg       string            `json:"msg"`
	Attrs     map[string]string `json:"attrs,omitempty"`
	At        time.Time         `json:"at"`
}

// ── hubClient ─────────────────────────────────────────────────────────────────

// hubClient holds per-connection state owned by the Hub.
type hubClient struct {
	id     string
	scope  Scope
	sendCh chan Envelope

	// replayCeil is the highest ring seq per subject that this client may
	// receive via replay, frozen when it first subscribes to that subject.
	//
	// It exists because registration and replay are two separate steps with a
	// gap between them (see Subscribe). Once registered, the client receives
	// live fan-out; anything published from that moment on must therefore not
	// also be replayed, or it arrives twice. The ceiling is the ring head at
	// registration: at-or-below it predates the subscription and is legitimate
	// catch-up, above it was already delivered live.
	//
	// Guarded by Hub.mu.
	replayCeil map[string]uint64
}

// ── subjectRing ───────────────────────────────────────────────────────────────

// subjectRing is a bounded circular buffer of recent TypePush envelopes for a
// single subscription subject, kept so clients can request replay of missed
// events on reconnect. It numbers its pushes consecutively from base+1.
type subjectRing struct {
	mu        sync.Mutex
	buf       [ringBufSize]Envelope
	pos       int       // next write slot (0-based, wraps at ringBufSize)
	count     int       // number of valid entries (0..ringBufSize)
	base      uint64    // the seq before the ring's first push
	lastSeq   uint64    // seq of the newest entry; base when the ring is empty
	lastWrite time.Time // when the newest entry was added
}

// newSubjectRing returns an empty ring whose first push gets seq base+1.
func newSubjectRing(base uint64) *subjectRing {
	return &subjectRing{base: base, lastSeq: base}
}

// add assigns env the ring's next seq, stores it and returns the seq. at is
// the write time.
func (r *subjectRing) add(env Envelope, at time.Time) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lastSeq++
	env.Seq = r.lastSeq
	r.lastWrite = at

	r.buf[r.pos] = env
	r.pos = (r.pos + 1) % ringBufSize
	if r.count < ringBufSize {
		r.count++
	}
	return r.lastSeq
}

// headSeq returns the highest seq assigned so far, or base when the ring is
// empty. Used to freeze a subscriber's replay ceiling at subscribe time.
func (r *subjectRing) headSeq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSeq
}

// replayGap reports whether a replay from sinceSeq could miss events: the
// ring no longer holds the push right after sinceSeq (it was overwritten, or
// it belonged to an earlier ring for the subject, on this server or a
// previous one), or sinceSeq is above any seq the ring has assigned. 0 and
// noReplaySeq name no position and never report a gap.
func (r *subjectRing) replayGap(sinceSeq uint64) bool {
	if sinceSeq == 0 || sinceSeq == noReplaySeq {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	beforeOldest := r.lastSeq - uint64(r.count) //nolint:gosec // G115: count is 0..ringBufSize
	return sinceSeq < beforeOldest || sinceSeq > r.lastSeq
}

// since returns all buffered envelopes with Seq strictly greater than
// sinceSeq, in chronological (oldest-first) order.  Returns nil when the ring
// is empty.  Callers pass 0 to replay all buffered messages (the hub never
// assigns seq 0, so every buffered entry satisfies seq > 0).
func (r *subjectRing) since(sinceSeq uint64) []Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.count == 0 {
		return nil
	}

	// Start index of the oldest entry.
	start := (r.pos - r.count + ringBufSize) % ringBufSize
	var out []Envelope
	for i := range r.count {
		e := r.buf[(start+i)%ringBufSize]
		if e.Seq > sinceSeq {
			out = append(out, e)
		}
	}
	return out
}

// ── Hub ───────────────────────────────────────────────────────────────────────

// Hub is the WebSocket fan-out hub.  It implements [Notifier] and routes
// scheduler events to subscribed WebSocket clients.
//
// Create with [NewHub]; the zero value is not usable.
type Hub struct {
	logger *slog.Logger

	// mu guards clients, subs, and rings.  Notify* methods briefly acquire a
	// read lock to read subs, then send to channels without holding the lock
	// so slow clients cannot stall the hub.
	mu      sync.RWMutex
	clients map[string]*hubClient            // clientID → client
	subs    map[string]map[string]*hubClient // subject → clientID → client
	rings   map[string]*subjectRing          // subject → ring buffer

	// owners resolves jobID → owner for envelopes that carry a job id but not
	// its owner (task events). Never nil after NewHub; its lookup may be.
	owners *ownerCache

	// ownerScoping reports whether any connected client can be owner-scoped,
	// i.e. whether auth is enabled. It gates the always-buffer behavior on the
	// job-summary paths (see NotifyJob). It is its own field rather than
	// inferred from owners.lookup != nil because "clients may be scoped" and
	// "ownership is resolvable" are different questions.
	ownerScoping bool

	// now is the hub's clock. It seeds new rings' seqs and stamps ring writes.
	now func() time.Time

	// seqHigh is the highest seq any ring of this hub has assigned. A new ring
	// starts above it (see ensureRingLocked).
	seqHigh atomic.Uint64

	// lastSweep is when sweepRings last ran (Unix nanoseconds). fanout runs
	// the sweep at most once per ringSweepEvery, so the hub needs no
	// goroutine of its own.
	lastSweep atomic.Int64

	// testAfterRingLookup, when set by a test, runs in fanout after an
	// existing ring is found and before the push is added to it, with h.mu
	// read-locked. Always nil in production.
	testAfterRingLookup func()
}

// HubOptions configures optional Hub behavior. The zero value is the auth-off
// hub: no owner scoping, no ownership resolution.
type HubOptions struct {
	// OwnerScoping enables per-client owner filtering of job-bearing
	// envelopes. Set it when auth is enabled. It also makes the job-summary
	// paths buffer unconditionally, so a client that subscribes moments after
	// an event can still replay it (see NotifyJob).
	OwnerScoping bool

	// JobOwner resolves a job id to its owner username. It returns a nil error
	// with an empty owner for a job that has none (submitted before auth was
	// enabled), and a non-nil error when the store could not answer; only the
	// former is memoized. Required when OwnerScoping is set: without it,
	// scoped clients receive no task events (fail closed).
	JobOwner func(jobID string) (string, error)
}

// NewHub creates a Hub ready for use.
func NewHub(logger *slog.Logger, opts HubOptions) *Hub {
	return newHub(logger, opts, time.Now)
}

// newHub is NewHub with an injectable clock.
func newHub(logger *slog.Logger, opts HubOptions, now func() time.Time) *Hub {
	h := &Hub{
		logger:       logger,
		clients:      make(map[string]*hubClient),
		subs:         make(map[string]map[string]*hubClient),
		rings:        make(map[string]*subjectRing),
		owners:       newOwnerCache(opts.JobOwner),
		ownerScoping: opts.OwnerScoping,
		now:          now,
	}
	h.lastSweep.Store(now().UnixNano())
	return h
}

// Register creates a hubClient for clientID and returns its send channel.
// The caller must start a goroutine that drains the channel and writes frames
// to the WebSocket connection.  Call [Hub.Deregister] when the connection
// closes.
//
// Calling Register for an already-registered clientID returns the existing
// send channel without creating a duplicate (idempotent).
func (h *Hub) Register(clientID string, scope Scope) chan Envelope {
	h.mu.Lock()
	defer h.mu.Unlock()

	if existing, ok := h.clients[clientID]; ok {
		return existing.sendCh
	}
	c := &hubClient{
		id:         clientID,
		scope:      scope,
		sendCh:     make(chan Envelope, clientSendBuf),
		replayCeil: make(map[string]uint64),
	}
	h.clients[clientID] = c
	return c.sendCh
}

// Deregister removes clientID from all subscriptions and closes its send
// channel so the send goroutine exits.  Safe to call multiple times.
func (h *Hub) Deregister(clientID string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	c, ok := h.clients[clientID]
	if !ok {
		return
	}
	delete(h.clients, clientID)

	for subject, members := range h.subs {
		delete(members, clientID)
		if len(members) == 0 {
			delete(h.subs, subject)
		}
	}

	close(c.sendCh)
}

// Subscribe registers clientID for push notifications on subject and replays
// the subject's buffered envelopes with Seq > sinceSeq into the client's send
// channel (best-effort; entries are dropped if the buffer is full). 0 replays
// everything buffered; noReplaySeq replays nothing.
//
// Returns an error if subject is not a recognized subscription subject or if
// clientID is not currently registered.
func (h *Hub) Subscribe(clientID, subject string, sinceSeq uint64) error {
	j, err := h.join(clientID, subject, sinceSeq)
	if err != nil {
		return err
	}

	// Replay outside the hub lock; ring has its own mutex. The scope check
	// mirrors fanout's: replay writes directly to the client channel, so
	// without it every buffered event would bypass filtering.
	for _, env := range j.ring.since(sinceSeq) {
		if env.Seq > j.replayCeil {
			// Published after this client subscribed, so fanout has already
			// delivered it live. Replaying it here is the duplicate.
			continue
		}
		if !j.c.scope.allows(env) {
			continue
		}
		select {
		case j.c.sendCh <- env:
		default:
			h.logger.WarnContext(
				context.Background(),
				"ws: hub: replay dropped (slow client)",
				slog.String("client_id", clientID),
				slog.String("subject", subject),
				slog.Uint64("seq", env.Seq),
			)
		}
	}

	h.logger.DebugContext(
		context.Background(),
		"ws: hub: subscribed",
		slog.String("client_id", clientID),
		slog.String("subject", subject),
		slog.Bool("replay", sinceSeq != noReplaySeq),
		slog.Bool("replay_gap", j.replayGap),
	)
	return nil
}

// Join registers clientID for push notifications on subject, as Subscribe
// does, but replays nothing. It reports whether a replay from sinceSeq would
// be incomplete (see subjectRing.replayGap), so the caller can tell the
// client before a following Subscribe call replays.
func (h *Hub) Join(clientID, subject string, sinceSeq uint64) (replayGap bool, err error) {
	j, err := h.join(clientID, subject, sinceSeq)
	if err != nil {
		return false, err
	}
	return j.replayGap, nil
}

// joined is what join hands to Subscribe and Join.
type joined struct {
	c          *hubClient
	ring       *subjectRing
	replayCeil uint64
	replayGap  bool
}

// join registers clientID on subject (idempotently) and returns its client,
// the subject's ring, the client's replay ceiling, and whether a replay from
// sinceSeq would be incomplete, all read under one hold of h.mu.
func (h *Hub) join(clientID, subject string, sinceSeq uint64) (joined, error) {
	if !isValidSubject(subject) {
		return joined{}, fmt.Errorf("unrecognized subject %q", subject)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clients[clientID]
	if !ok {
		return joined{}, fmt.Errorf("ws: hub: client %q not registered", clientID)
	}
	if h.subs[subject] == nil {
		h.subs[subject] = make(map[string]*hubClient)
	}
	ring := h.ensureRingLocked(subject)
	if _, already := h.subs[subject][clientID]; !already {
		// First subscription to this subject. Freeze the replay ceiling at the
		// ring's current head, in the same critical section that makes the
		// client visible to fanout; otherwise an event published between the
		// two would slip in above the ceiling and be both delivered live and
		// replayed.
		c.replayCeil[subject] = ring.headSeq()
	}
	h.subs[subject][clientID] = c
	return joined{
		c:          c,
		ring:       ring,
		replayCeil: c.replayCeil[subject],
		replayGap:  ring.replayGap(sinceSeq),
	}, nil
}

// Unsubscribe removes clientID from subject's subscription set.
// No-op when clientID is not subscribed to subject.
func (h *Hub) Unsubscribe(clientID, subject string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	members, ok := h.subs[subject]
	if !ok {
		return
	}
	delete(members, clientID)
	if len(members) == 0 {
		delete(h.subs, subject)
	}
	// Drop the frozen ceiling so a later re-subscribe takes a fresh one at the
	// then-current ring head. Keeping the stale value would wrongly suppress
	// replay of everything that arrived while the client was unsubscribed,
	// which is the catch-up replay exists for.
	if c, ok := h.clients[clientID]; ok {
		delete(c.replayCeil, subject)
	}
}

// ── Notifier implementation ───────────────────────────────────────────────────

// NotifyTask fans a task-status change to:
//   - SubjectJobs subscribers (job-summary view of the event)
//   - "jobs/{jobID}/tasks" subscribers (per-job task detail)
func (h *Hub) NotifyTask(e TaskEvent) {
	now := e.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}

	// Job-summary push (SubjectJobs) — ring it even when no clients are
	// currently subscribed, so a scoped client that subscribes moments later
	// can replay it via since_seq: 0 and have it filtered by Scope.allows,
	// rather than never buffering it. That matters only when the hub can have
	// scoped clients (auth on). With auth off this falls back to the
	// hasSubscribers guard, so the highest-frequency event in the system does
	// not marshal JSON and take the ring mutex on every task transition with
	// nobody connected.
	if h.ownerScoping || h.hasSubscribers(SubjectJobs) {
		env, err := buildEnvelope(SubjectJobs, JobSummaryPush{
			JobID:      e.JobID,
			TaskID:     e.TaskID,
			Status:     e.Status,
			Progress:   e.Progress,
			StatusText: e.StatusText,
			UpdatedAt:  now,
		})
		if err == nil {
			env.ownerScoped = true
			env.owner = h.resolveOwner("", e.JobID)
			h.fanout(SubjectJobs, env)
		} else {
			h.logger.WarnContext(context.Background(), "ws: hub: NotifyTask jobs envelope", slog.Any("error", err))
		}
	}

	// Per-job task-update push — skip marshal when no subscribers.
	taskSubject := fmt.Sprintf(SubjectJobTasksFmt, e.JobID)
	if h.hasSubscribers(taskSubject) {
		if env, err := buildEnvelope(taskSubject, TaskUpdatePush{
			JobID:               e.JobID,
			TaskID:              e.TaskID,
			Name:                e.Name,
			Status:              e.Status,
			WorkerID:            e.WorkerID,
			UnschedulableReason: e.UnschedulableReason,
			Progress:            e.Progress,
			StatusText:          e.StatusText,
			UpdatedAt:           now,
		}); err == nil {
			h.fanout(taskSubject, env)
		} else {
			h.logger.WarnContext(context.Background(), "ws: hub: NotifyTask tasks envelope", slog.Any("error", err))
		}
	}
}

// NotifyWorker fans a worker-status change to all SubjectWorkers subscribers.
func (h *Hub) NotifyWorker(e WorkerEvent) {
	if !h.hasSubscribers(SubjectWorkers) {
		return
	}
	env, err := buildEnvelope(SubjectWorkers, WorkerStatusPush(e))
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyWorker envelope", slog.Any("error", err))
		return
	}
	h.fanout(SubjectWorkers, env)
}

// NotifyLog fans a log chunk to clients subscribed to "tasks/{taskID}/logs".
// The envelope is always stored in the ring buffer so late subscribers can
// replay it via since_seq: 0 even when no clients are active at emit time.
func (h *Hub) NotifyLog(e LogEvent) {
	at := e.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	logSubject := fmt.Sprintf(SubjectTaskLogsFmt, e.TaskID)
	env, err := buildEnvelope(logSubject, TaskLogPush{
		TaskID:    e.TaskID,
		AttemptID: e.AttemptID,
		SeqNum:    e.SeqNum,
		Stream:    e.Stream,
		Data:      e.Data,
		At:        at,
	})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyLog envelope", slog.Any("error", err))
		return
	}
	h.fanout(logSubject, env)
}

// NotifyJob fans a job-status change to all SubjectJobs subscribers.
//
// When the hub does owner scoping (auth on), the envelope is always stored in
// the ring buffer (like NotifyLog), even when no clients are currently
// subscribed: a scoped client that subscribes moments later must be able to
// replay it via since_seq: 0 and have it filtered by Scope.allows, rather than
// find it never buffered. With auth off there are no scoped clients to
// replay for, so this falls back to the hasSubscribers guard to keep the
// auth-off hot path cheap: zero marshal, zero ring-mutex acquisition, with
// nobody connected.
func (h *Hub) NotifyJob(e JobEvent) {
	if !h.ownerScoping && !h.hasSubscribers(SubjectJobs) {
		return
	}

	now := e.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	env, err := buildEnvelope(SubjectJobs, JobSummaryPush{
		JobID:     e.JobID,
		Name:      e.Name,
		Owner:     e.Owner,
		QueueID:   e.QueueID,
		Status:    e.Status,
		Change:    e.Change,
		UpdatedAt: now,
	})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyJob envelope", slog.Any("error", err))
		return
	}
	env.ownerScoped = true
	env.owner = h.resolveOwner(e.Owner, e.JobID)
	h.fanout(SubjectJobs, env)
}

// NotifyDiag fans a diagnostic log record to all SubjectDiagnostics subscribers.
func (h *Hub) NotifyDiag(e DiagEvent) {
	if !h.hasSubscribers(SubjectDiagnostics) {
		return
	}
	at := e.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	env, err := buildEnvelope(SubjectDiagnostics, DiagnosticsPush{
		Component: e.Component,
		Level:     e.Level,
		Msg:       e.Msg,
		Attrs:     e.Attrs,
		At:        at,
	})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyDiag envelope", slog.Any("error", err))
		return
	}
	h.fanout(SubjectDiagnostics, env)
}

// ── internal helpers ──────────────────────────────────────────────────────────

// resolveOwner returns owner when it is already known (non-empty), otherwise
// falls back to the owner-cache lookup keyed by jobID.
//
// Shared by NotifyJob and NotifyTask: most NotifyJob call sites leave
// JobEvent.Owner empty and TaskEvent carries no owner field, so both need the
// cache. NotifyJob skips it when its caller already has the owner.
func (h *Hub) resolveOwner(owner, jobID string) string {
	if owner != "" {
		return owner
	}
	return h.owners.get(jobID)
}

// hasSubscribers reports whether subject currently has at least one subscribed
// client.  Used by Notify* methods to skip JSON marshaling when there is nobody
// to deliver to.
func (h *Hub) hasSubscribers(subject string) bool {
	h.mu.RLock()
	n := len(h.subs[subject])
	h.mu.RUnlock()
	return n > 0
}

// fanout assigns a hub-level seq to env, stores it in the subject's ring
// buffer, and delivers a copy to each subscribed client.  When a client's
// send buffer is full the message is dropped for it, with a warning logged,
// rather than blocking fanout.
//
// The ring write and the copy of the subscriber set happen under one hold of
// h.mu, which closes two windows. A sweep (which takes h.mu for writing)
// cannot delete the ring between finding it and writing to it, which would
// lose the push to replay. And a client subscribing (also under h.mu) sees
// the push either as already buffered, below its replay ceiling, or as live,
// never both.
func (h *Hub) fanout(subject string, env Envelope) {
	now := h.now()
	seq, clients := h.addToRing(subject, env, now)
	env.Seq = seq

	for _, c := range clients {
		if !c.scope.allows(env) {
			continue
		}
		select {
		case c.sendCh <- env:
		default:
			h.logger.WarnContext(
				context.Background(),
				"ws: hub: push dropped (slow client)",
				slog.String("client_id", c.id),
				slog.String("subject", subject),
				slog.Uint64("seq", seq),
			)
		}
	}
	h.maybeSweep(now)
}

// addToRing stores env in subject's ring (creating the ring if needed) and
// returns the assigned seq and a snapshot of subject's subscribers, both taken
// under one hold of h.mu (see fanout).
func (h *Hub) addToRing(subject string, env Envelope, at time.Time) (uint64, []*hubClient) {
	h.mu.RLock()
	if ring := h.rings[subject]; ring != nil {
		if h.testAfterRingLookup != nil {
			h.testAfterRingLookup()
		}
		seq := ring.add(env, at)
		h.raiseSeqHigh(seq)
		clients := h.subscribersLocked(subject)
		h.mu.RUnlock()
		return seq, clients
	}
	h.mu.RUnlock()

	h.mu.Lock()
	defer h.mu.Unlock()
	seq := h.ensureRingLocked(subject).add(env, at)
	h.raiseSeqHigh(seq)
	return seq, h.subscribersLocked(subject)
}

// raiseSeqHigh records seq as assigned. Pushes to different rings run
// concurrently under h.mu's read lock, so it is a compare-and-swap loop.
func (h *Hub) raiseSeqHigh(seq uint64) {
	for {
		high := h.seqHigh.Load()
		if seq <= high || h.seqHigh.CompareAndSwap(high, seq) {
			return
		}
	}
}

// subscribersLocked copies subject's subscribers so they can be sent to after
// h.mu is released. Caller must hold h.mu.
func (h *Hub) subscribersLocked(subject string) []*hubClient {
	members := h.subs[subject]
	clients := make([]*hubClient, 0, len(members))
	for _, c := range members {
		clients = append(clients, c)
	}
	return clients
}

// maybeSweep runs sweepRings when ringSweepEvery has passed since the last
// sweep. Concurrent callers race on a compare-and-swap, so one sweeps.
func (h *Hub) maybeSweep(now time.Time) {
	last := h.lastSweep.Load()
	if now.UnixNano()-last < int64(ringSweepEvery) {
		return
	}
	if !h.lastSweep.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	h.sweepRings(now)
}

// sweepRings deletes every ring that has no subscribers and has not been
// written for ringIdleTTL, and returns how many it deleted. A later push to
// the subject creates a fresh ring, whose seqs start above any cursor a
// client holds from before (see ensureRingLocked).
func (h *Hub) sweepRings(now time.Time) int {
	cutoff := now.Add(-ringIdleTTL)
	h.mu.Lock()
	deleted := 0
	for subject, ring := range h.rings {
		if len(h.subs[subject]) > 0 {
			continue
		}
		ring.mu.Lock()
		idle := ring.lastWrite.Before(cutoff)
		ring.mu.Unlock()
		if idle {
			delete(h.rings, subject)
			deleted++
		}
	}
	remaining := len(h.rings)
	h.mu.Unlock()

	if deleted > 0 {
		h.logger.DebugContext(
			context.Background(),
			"ws: hub: evicted idle replay rings",
			slog.Int("evicted", deleted),
			slog.Int("remaining", remaining),
		)
	}
	return deleted
}

// ensureRingLocked returns (creating if absent) the ring for subject.
// Caller must hold h.mu for writing, which also keeps seqHigh still.
//
// A new ring numbers its pushes from the clock's Unix time in microseconds
// (about 1.8e15 in 2027, well under 2^53, so JavaScript clients read every
// seq exactly), or from above every seq this hub has assigned if that is
// higher. So the ring that replaces an evicted one, the first ring for a
// subject after a server restart, and the first after an HA leader change
// all start above the seqs clients hold for that subject, as long as the
// subject's previous rings averaged under one push per microsecond and the
// clock has not stepped back further than that margin. A client resuming
// from such a cursor is told replay is incomplete (see subjectRing.replayGap).
func (h *Hub) ensureRingLocked(subject string) *subjectRing {
	if r, ok := h.rings[subject]; ok {
		return r
	}
	clock := uint64(max(h.now().UnixMicro(), 0))
	r := newSubjectRing(max(clock, h.seqHigh.Load()))
	h.rings[subject] = r
	return r
}

// buildEnvelope constructs a TypePush Envelope for subject, marshaling payload
// to JSON.  Seq is set to zero here and assigned by [subjectRing.add].
func buildEnvelope(subject string, payload any) (Envelope, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, fmt.Errorf("marshal push payload for %q: %w", subject, err)
	}
	return Envelope{
		Type:    TypePush,
		Subject: subject,
		Payload: json.RawMessage(raw),
	}, nil
}

// isValidSubject reports whether subject is a recognized subscription subject.
// Resource IDs within subject patterns are validated for structural correctness
// only (non-empty); the store is not queried.
func isValidSubject(subject string) bool {
	switch subject {
	case SubjectJobs, SubjectWorkers, SubjectDiagnostics:
		return true
	}
	// "jobs/{id}/tasks" — e.g. "jobs/abc123/tasks"
	{
		const pre, suf = "jobs/", "/tasks"
		if len(subject) > len(pre)+len(suf) &&
			strings.HasPrefix(subject, pre) &&
			strings.HasSuffix(subject, suf) {
			return true
		}
	}
	// "tasks/{id}/logs" — e.g. "tasks/abc123/logs"
	{
		const pre, suf = "tasks/", "/logs"
		if len(subject) > len(pre)+len(suf) &&
			strings.HasPrefix(subject, pre) &&
			strings.HasSuffix(subject, suf) {
			return true
		}
	}
	return false
}

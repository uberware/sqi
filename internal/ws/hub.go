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
//     [Hub.Join], which adds the client to the subject's fan-out set and
//     takes the replay it owes from the subject's ring buffer (every buffered
//     envelope when SinceSeq is 0, otherwise those after SinceSeq) along with
//     whether that replay misses events. After writing the ack the read loop
//     calls [Hub.Replay] to queue the replay into the client's send channel.
//     [Hub.Subscribe] does both at once. A client already holding
//     [HubOptions.MaxSubscriptions] subjects is refused a new one before any
//     ring is created for it.
//
//  3. When the scheduler processes a NATS message it calls one of the
//     Notify* methods ([Notifier] implementation):
//       a. Build a TypePush [Envelope] with the subject-specific payload. Most
//          subjects skip this when nobody is subscribed, and mark the
//          subject's ring so a later resume is told it missed the push; log
//          subjects, and jobs with auth on, always continue.
//       b. Store the envelope in the subject's ring buffer, creating the ring
//          on the subject's first push, which assigns it the subject's next
//          sequence number. A ring with no subscribers and no write for
//          ringIdleTTL is evicted by a sweep that fanout runs at most once per
//          ringSweepEvery.
//       c. Fan out to every client subscribed to that subject; if the client's
//          send buffer is full the message is dropped (per-client backpressure)
//          and the subject is marked on the client. The connection takes the
//          marks with [Hub.TakeOverflow] once its queue drains and sends one
//          TypeOverflow message for each (see [Hub.OverflowSignal]). A replay
//          dropped by [Hub.Replay] is marked the same way, and so is a job
//          event the server could not build ([Hub.NotifyJobMissed]).
//
//  4. [Hub.Deregister] removes the client from all subscriptions and closes its
//     send channel so the send goroutine exits cleanly; its overflow marks go
//     with it, and [Hub.Unsubscribe] clears the subject's. A subject whose last
//     subscriber leaves (here or by [Hub.Unsubscribe]) loses its ring at once
//     when the ring holds no push.
//
// # Sequence numbers
//
// Each subject's ring numbers its pushes consecutively. A new ring starts at
// the server clock in Unix microseconds, or above every seq this hub has
// assigned if that is higher, so seqs keep increasing across an eviction, a
// server restart and an HA leader change (see ensureRingLocked). Clients
// pass the Seq of the last received push as a SinceSeq cursor when
// reconnecting and receive any missed events still in the ring buffer; the
// replay gap Join reports says when the buffer cannot supply all of them.
//
// # Subjects
//
// Seven subscription subjects are supported:
//
//	"jobs"              — aggregate job-summary events
//	"jobs/{id}"         — one job's own summary events
//	"jobs/{id}/tasks"   — per-job task-level updates
//	"workers"           — worker status events
//	"tasks/{id}/logs"   — live task log chunks
//	"diagnostics"       — diagnostic log records from the server and workers
//	"labels"            — a label or a product's default labels changed

package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
	Change string `json:"change,omitempty"`
	// Kind is [TaskKindStatus] or [TaskKindProgress] on a task-status push,
	// omitted on a job-status push.
	Kind      string    `json:"kind,omitempty"`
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
	Kind                string    `json:"kind"` // TaskKindStatus or TaskKindProgress
	UpdatedAt           time.Time `json:"updated_at"`
}

// WorkerStatusPush is the TypePush payload of a [SubjectWorkers] push of kind
// [WorkerKindStatus], built from a [WorkerEvent].
type WorkerStatusPush struct {
	Kind     string `json:"kind"` // WorkerKindStatus
	WorkerID string `json:"worker_id"`
	Name     string `json:"name,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	FarmID   string `json:"farm_id,omitempty"`
	Status   string `json:"status"`
}

// FarmAlertPush is the TypePush payload of a [SubjectWorkers] push of kind
// [WorkerKindFarmAlert]. Reason is empty when the alert was cleared.
type FarmAlertPush struct {
	Kind   string `json:"kind"` // WorkerKindFarmAlert
	FarmID string `json:"farm_id"`
	Reason string `json:"reason"`
}

// LabelsPush is the TypePush payload for [SubjectLabels] subscriptions. It is
// empty: clients re-read the labels and whatever shows them. It names no job,
// so it is not owner-scoped.
type LabelsPush struct{}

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

	// sendMu orders every send on sendCh against its close. fanout and Replay
	// send without holding Hub.mu, so a client can be deregistered between
	// their snapshot of it and the send, and a send on a closed channel
	// panics. Sends never block, so it is held only briefly.
	sendMu sync.Mutex
	closed bool // sendCh is closed; guarded by sendMu

	// overflow holds the subjects a push was dropped for because sendCh was
	// full, until [Hub.TakeOverflow] takes them. Guarded by sendMu, so a
	// subject is marked in the same critical section that finds sendCh full.
	overflow map[string]struct{}

	// overflowSig receives, without blocking, each time a subject is newly
	// added to overflow (see [Hub.OverflowSignal]). Capacity 1.
	overflowSig chan struct{}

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

// trySend queues env without blocking. It reports false only when the buffer
// is full, and then marks env's subject as overflowed; a client already
// deregistered drops env and reports true, since it is gone rather than slow.
func (c *hubClient) trySend(env Envelope) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return true
	}
	select {
	case c.sendCh <- env:
		return true
	default:
		c.markOverflowLocked(env.Subject)
		return false
	}
}

// markOverflowLocked adds subject to c.overflow and, when it is new there,
// signals overflowSig. Caller must hold c.sendMu.
func (c *hubClient) markOverflowLocked(subject string) {
	if _, marked := c.overflow[subject]; marked {
		return
	}
	if c.overflow == nil {
		c.overflow = make(map[string]struct{})
	}
	c.overflow[subject] = struct{}{}
	select {
	case c.overflowSig <- struct{}{}:
	default:
	}
}

// markOverflow marks subject as overflowed unless the client has gone.
func (c *hubClient) markOverflow(subject string) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.closed {
		c.markOverflowLocked(subject)
	}
}

// takeOverflow returns c.overflow and clears it.
func (c *hubClient) takeOverflow() map[string]struct{} {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	marked := c.overflow
	c.overflow = nil
	return marked
}

// clearOverflow removes subject from c.overflow.
func (c *hubClient) clearOverflow(subject string) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	delete(c.overflow, subject)
}

// closeSend closes sendCh so the connection's send goroutine exits. No send
// follows it.
func (c *hubClient) closeSend() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.closed = true
	close(c.sendCh)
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

	// skippedAfter is lastSeq when the hub last dropped a push for this
	// subject because it had no subscribers (see Hub.watched), or 0 if it
	// never has. The dropped push got no seq, so it falls between
	// skippedAfter and the next seq, and a replay from any cursor at or below
	// skippedAfter misses it.
	skippedAfter uint64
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

// markSkipped records that the hub dropped a push for this subject instead
// of adding it (see skippedAfter).
func (r *subjectRing) markSkipped() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.skippedAfter = r.lastSeq
}

// replay returns the buffered envelopes with Seq greater than sinceSeq, as
// since does, and whether that replay misses events (see replayGapLocked),
// both read under one hold of r.mu.
func (r *subjectRing) replay(sinceSeq uint64) (envs []Envelope, gap bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sinceLocked(sinceSeq), r.replayGapLocked(sinceSeq)
}

// replayGapLocked reports whether a replay from sinceSeq could miss events:
// the ring no longer holds the push right after sinceSeq (it was
// overwritten, or it belonged to an earlier ring for the subject, on this
// server or a previous one), the hub dropped a push after sinceSeq because
// the subject had no subscribers, or sinceSeq is above any seq the ring has
// assigned. 0 and noReplaySeq name no position and never report a gap.
// Caller must hold r.mu.
func (r *subjectRing) replayGapLocked(sinceSeq uint64) bool {
	if sinceSeq == 0 || sinceSeq == noReplaySeq {
		return false
	}
	beforeOldest := r.lastSeq - uint64(r.count) //nolint:gosec // G115: count is 0..ringBufSize
	return sinceSeq < beforeOldest || sinceSeq <= r.skippedAfter || sinceSeq > r.lastSeq
}

// since returns all buffered envelopes with Seq strictly greater than
// sinceSeq, in chronological (oldest-first) order.  Returns nil when the ring
// is empty.  Callers pass 0 to replay all buffered messages (the hub never
// assigns seq 0, so every buffered entry satisfies seq > 0).
func (r *subjectRing) since(sinceSeq uint64) []Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sinceLocked(sinceSeq)
}

// sinceLocked is since for a caller that holds r.mu.
func (r *subjectRing) sinceLocked(sinceSeq uint64) []Envelope {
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

	// maxSubs is [HubOptions.MaxSubscriptions]; 0 means no cap.
	maxSubs int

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

	// testBeforeSend, when set by a test, runs in fanout after the subscriber
	// snapshot is taken and h.mu released, and before the sends. Always nil in
	// production.
	testBeforeSend func()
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

	// MaxSubscriptions is the most subjects one client may hold at once
	// (http.websocket.max_subscriptions); 0 means no cap. A subject's ring is
	// never evicted while it has a subscriber, so without a cap one client
	// subscribed to many subjects keeps every one of their rings alive.
	MaxSubscriptions int
}

// ErrTooManySubscriptions is returned by [Hub.Join] and [Hub.Subscribe] when
// the client already holds [HubOptions.MaxSubscriptions] subjects.
var ErrTooManySubscriptions = errors.New("too many subscriptions")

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
		maxSubs:      opts.MaxSubscriptions,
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
		id:          clientID,
		scope:       scope,
		sendCh:      make(chan Envelope, clientSendBuf),
		overflowSig: make(chan struct{}, 1),
		replayCeil:  make(map[string]uint64),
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
			h.dropEmptyRingLocked(subject)
		}
	}

	c.closeSend()
}

// Subscribe registers clientID for push notifications on subject and replays
// the subject's buffered envelopes with Seq > sinceSeq into the client's send
// channel (best-effort; entries are dropped if the buffer is full). 0 replays
// everything buffered; noReplaySeq replays nothing.
//
// Returns an error if subject is not a recognized subscription subject, if
// clientID is not currently registered, or if the client already holds
// [HubOptions.MaxSubscriptions] other subjects ([ErrTooManySubscriptions]).
func (h *Hub) Subscribe(clientID, subject string, sinceSeq uint64) error {
	j, err := h.Join(clientID, subject, sinceSeq)
	if err != nil {
		return err
	}
	h.Replay(j)
	return nil
}

// Joined is a subscription made by [Hub.Join], holding the replay it owes the
// client.
type Joined struct {
	// ReplayGap reports that the replay does not hold every event after the
	// subscribe's sinceSeq (see subjectRing.replayGapLocked).
	ReplayGap bool

	c        *hubClient
	subject  string
	sinceSeq uint64
	replay   []Envelope
}

// Join registers clientID for push notifications on subject, as Subscribe
// does, but replays nothing: it returns the subscription, whose ReplayGap the
// caller can report to the client before calling [Hub.Replay].
//
// Returns an error if subject is not a recognized subscription subject, if
// clientID is not currently registered, or if the client already holds
// [HubOptions.MaxSubscriptions] other subjects ([ErrTooManySubscriptions]).
func (h *Hub) Join(clientID, subject string, sinceSeq uint64) (Joined, error) {
	if !isValidSubject(subject) {
		return Joined{}, fmt.Errorf("unrecognized subject %q", subject)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.clients[clientID]
	if !ok {
		return Joined{}, fmt.Errorf("ws: hub: client %q not registered", clientID)
	}
	if h.atCapLocked(c, subject) {
		return Joined{}, fmt.Errorf(
			"%w: a connection may hold at most %d (http.websocket.max_subscriptions); unsubscribe from one first",
			ErrTooManySubscriptions, h.maxSubs,
		)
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

	// The replay is taken here, in the same critical section that computes
	// the gap, so it is exactly the replay the gap describes: pushes that
	// arrive before Replay sends it cannot overwrite it in the ring.
	envs, gap := ring.replay(sinceSeq)
	ceil := c.replayCeil[subject]
	replay := envs[:0]
	for _, env := range envs {
		// An envelope above the ceiling was published after this client
		// subscribed, so fanout has already delivered it live. The scope
		// check mirrors fanout's: replay writes directly to the client
		// channel, so without it every buffered event would bypass filtering.
		if env.Seq <= ceil && c.scope.allows(env) {
			replay = append(replay, env)
		}
	}
	return Joined{ReplayGap: gap, c: c, subject: subject, sinceSeq: sinceSeq, replay: replay}, nil
}

// atCapLocked reports whether c may not subscribe to subject: the hub has a
// cap, c does not hold subject already (a re-subscribe takes no new slot), and
// c holds the cap's worth of subjects. c's replayCeil has one key per subject
// it holds (set on its first subscribe, deleted on Unsubscribe), so it is the
// count. The caller holds h.mu.
func (h *Hub) atCapLocked(c *hubClient, subject string) bool {
	if h.maxSubs <= 0 {
		return false
	}
	if _, held := c.replayCeil[subject]; held {
		return false
	}
	return len(c.replayCeil) >= h.maxSubs
}

// Replay queues j's replay into the client's send channel (best-effort;
// entries are dropped if the buffer is full).
func (h *Hub) Replay(j Joined) {
	for _, env := range j.replay {
		if !j.c.trySend(env) {
			h.logger.WarnContext(
				context.Background(),
				"ws: hub: replay dropped (slow client)",
				slog.String("client_id", j.c.id),
				slog.String("subject", j.subject),
				slog.Uint64("seq", env.Seq),
			)
		}
	}

	h.logger.DebugContext(
		context.Background(),
		"ws: hub: subscribed",
		slog.String("client_id", j.c.id),
		slog.String("subject", j.subject),
		slog.Bool("replay", j.sinceSeq != noReplaySeq),
		slog.Bool("replay_gap", j.ReplayGap),
	)
}

// TakeOverflow returns, sorted and without repeats, the subjects among held
// and those for which a push to clientID was dropped because its send buffer
// was full since the last call, keeping only subjects the client still holds,
// and clears the marks. It returns nil for a client that is not registered.
func (h *Hub) TakeOverflow(clientID string, held ...string) []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.clients[clientID]
	if !ok {
		return nil
	}
	marked := c.takeOverflow()
	subjects := make([]string, 0, len(marked)+len(held))
	for subject := range marked {
		subjects = append(subjects, subject)
	}
	subjects = append(subjects, held...)
	// A push fanned out before an unsubscribe can be dropped after it, and a
	// held subject can be unsubscribed before it is written; only a subject
	// the client still holds is reported.
	subjects = slices.DeleteFunc(subjects, func(subject string) bool {
		_, holds := c.replayCeil[subject]
		return !holds
	})
	slices.Sort(subjects)
	return slices.Compact(subjects)
}

// OverflowSignal returns clientID's overflow signal: a channel with capacity 1
// that receives (without blocking the sender) each time a subject is newly
// marked for [Hub.TakeOverflow]. It returns nil for a client that is not
// registered.
func (h *Hub) OverflowSignal(clientID string) <-chan struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if c, ok := h.clients[clientID]; ok {
		return c.overflowSig
	}
	return nil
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
		h.dropEmptyRingLocked(subject)
	}
	// Drop the frozen ceiling so a later re-subscribe takes a fresh one at the
	// then-current ring head. Keeping the stale value would wrongly suppress
	// replay of everything that arrived while the client was unsubscribed,
	// which is the catch-up replay exists for.
	if c, ok := h.clients[clientID]; ok {
		delete(c.replayCeil, subject)
		c.clearOverflow(subject)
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
	kind := e.Kind
	if kind == "" {
		kind = TaskKindStatus
	}

	// Job-summary push (SubjectJobs) — ring it even when no clients are
	// currently subscribed, so a scoped client that subscribes moments later
	// can replay it via since_seq: 0 and have it filtered by Scope.allows,
	// rather than never buffering it. That matters only when the hub can have
	// scoped clients (auth on). With auth off this falls back to the
	// watched guard, so the highest-frequency event in the system does
	// not marshal JSON and write a ring on every task transition with
	// nobody connected.
	if h.ownerScoping || h.watched(SubjectJobs) {
		env, err := buildEnvelope(SubjectJobs, JobSummaryPush{
			JobID:      e.JobID,
			TaskID:     e.TaskID,
			Status:     e.Status,
			Progress:   e.Progress,
			StatusText: e.StatusText,
			Kind:       kind,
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
	if h.watched(taskSubject) {
		if env, err := buildEnvelope(taskSubject, TaskUpdatePush{
			JobID:               e.JobID,
			TaskID:              e.TaskID,
			Name:                e.Name,
			Status:              e.Status,
			WorkerID:            e.WorkerID,
			UnschedulableReason: e.UnschedulableReason,
			Progress:            e.Progress,
			StatusText:          e.StatusText,
			Kind:                kind,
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
	if !h.watched(SubjectWorkers) {
		return
	}
	env, err := buildEnvelope(SubjectWorkers, WorkerStatusPush{
		Kind: WorkerKindStatus, WorkerID: e.WorkerID, Name: e.Name, Hostname: e.Hostname, FarmID: e.FarmID, Status: e.Status,
	})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyWorker envelope", slog.Any("error", err))
		return
	}
	h.fanout(SubjectWorkers, env)
}

// NotifyFarmAlert fans a farm failure alert change to all SubjectWorkers
// subscribers.
func (h *Hub) NotifyFarmAlert(e FarmAlertEvent) {
	if !h.watched(SubjectWorkers) {
		return
	}
	env, err := buildEnvelope(SubjectWorkers, FarmAlertPush{
		Kind: WorkerKindFarmAlert, FarmID: e.FarmID, Reason: e.Reason,
	})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyFarmAlert envelope", slog.Any("error", err))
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

// NotifyJob fans a job-status change to all SubjectJobs subscribers and to the
// subscribers of that job's own jobs/{id} subject, which is buffered only while
// watched.
//
// When the hub does owner scoping (auth on), the envelope is always stored in
// the ring buffer (like NotifyLog), even when no clients are currently
// subscribed: a scoped client that subscribes moments later must be able to
// replay it via since_seq: 0 and have it filtered by Scope.allows, rather than
// find it never buffered. With auth off there are no scoped clients to
// replay for, so this falls back to the watched guard to keep the
// auth-off hot path cheap: no marshal and no ring write with
// nobody connected.
func (h *Hub) NotifyJob(e JobEvent) {
	jobSubject := fmt.Sprintf(SubjectJobFmt, e.JobID)
	fanJobs := h.ownerScoping || h.watched(SubjectJobs)
	fanJob := h.watched(jobSubject)
	if !fanJobs && !fanJob {
		return
	}

	now := e.UpdatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	push := JobSummaryPush{
		JobID:     e.JobID,
		Name:      e.Name,
		Owner:     e.Owner,
		QueueID:   e.QueueID,
		Status:    e.Status,
		Change:    e.Change,
		UpdatedAt: now,
	}
	if fanJobs {
		env, err := buildEnvelope(SubjectJobs, push)
		if err != nil {
			h.logger.WarnContext(context.Background(), "ws: hub: NotifyJob envelope", slog.Any("error", err))
			return
		}
		env.ownerScoped = true
		env.owner = h.resolveOwner(e.Owner, e.JobID)
		h.fanout(SubjectJobs, env)
	}
	if fanJob {
		// Authorized once at subscribe time, like jobs/{id}/tasks.
		env, err := buildEnvelope(jobSubject, push)
		if err != nil {
			h.logger.WarnContext(context.Background(), "ws: hub: NotifyJob envelope", slog.Any("error", err))
			return
		}
		h.fanout(jobSubject, env)
	}
}

// NotifyJobMissed implements [Notifier]: it marks the job's subject and
// [SubjectJobs] as overflowed on every client subscribed to them, so each gets
// an overflow once the pushes already queued for it are written. The overflow
// carries no job data, so a job-list subscriber that cannot see the job learns
// only that it should re-read.
func (h *Hub) NotifyJobMissed(jobID string) {
	for _, subject := range []string{fmt.Sprintf(SubjectJobFmt, jobID), SubjectJobs} {
		h.mu.RLock()
		clients := h.subscribersLocked(subject)
		h.mu.RUnlock()
		for _, c := range clients {
			c.markOverflow(subject)
		}
	}
}

// NotifyLabels fans a [LabelsPush] to all SubjectLabels subscribers.
func (h *Hub) NotifyLabels() {
	if !h.watched(SubjectLabels) {
		return
	}
	env, err := buildEnvelope(SubjectLabels, LabelsPush{})
	if err != nil {
		h.logger.WarnContext(context.Background(), "ws: hub: NotifyLabels envelope", slog.Any("error", err))
		return
	}
	h.fanout(SubjectLabels, env)
}

// NotifyDiag fans a diagnostic log record to all SubjectDiagnostics subscribers.
func (h *Hub) NotifyDiag(e DiagEvent) {
	if !h.watched(SubjectDiagnostics) {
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

// watched reports whether subject currently has at least one subscribed
// client. Notify* methods that skip a push when it has none (to save the JSON
// marshaling) call it, and it marks the subject's ring, if there is one, so a
// client resuming from an earlier cursor is told the replay misses the
// skipped push (see subjectRing.skippedAfter). The check and the mark happen
// under one hold of h.mu, so no subscriber can join between them.
func (h *Hub) watched(subject string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.subs[subject]) > 0 {
		return true
	}
	if ring := h.rings[subject]; ring != nil {
		ring.markSkipped()
	}
	return false
}

// fanout stores env in the subject's ring buffer, which assigns its seq, and
// delivers a copy to each subscribed client.  When a client's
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

	if h.testBeforeSend != nil {
		h.testBeforeSend()
	}
	for _, c := range clients {
		if !c.scope.allows(env) {
			continue
		}
		if !c.trySend(env) {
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

// dropEmptyRingLocked deletes subject's ring when it holds no push, called as
// its last subscriber leaves. A subscribe creates the ring of a subject
// nothing has written, and without this the ring would wait for the idle
// sweep, so a client cycling subscribe and unsubscribe (or reconnecting) over
// fresh subjects could pile up rings far past the subscription cap. An empty
// ring has nothing to replay, and the ring a later push or subscribe creates
// starts its seqs above any cursor a client holds (see ensureRingLocked), so
// dropping it loses nothing. A ring with pushes is kept for replay until the
// sweep drops it. Caller must hold h.mu for writing.
func (h *Hub) dropEmptyRingLocked(subject string) {
	r, ok := h.rings[subject]
	if !ok {
		return
	}
	r.mu.Lock()
	empty := r.count == 0
	r.mu.Unlock()
	if empty {
		delete(h.rings, subject)
	}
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
// clock has not stepped back further than that margin (after an HA leader
// change, the new leader's clock must not be that far behind the old one's).
// A client resuming from such a cursor is told replay is incomplete (see
// subjectRing.replayGapLocked).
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
	case SubjectJobs, SubjectWorkers, SubjectDiagnostics, SubjectLabels:
		return true
	}
	// "jobs/{id}" — a single non-empty id segment, e.g. "jobs/abc123"
	if id, ok := strings.CutPrefix(subject, "jobs/"); ok && id != "" && !strings.Contains(id, "/") {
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

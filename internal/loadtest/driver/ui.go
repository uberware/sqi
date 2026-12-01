// SPDX-License-Identifier: AGPL-3.0-or-later

package driver

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/uberware/sqi/internal/loadtest/internal/sleep"

	"github.com/uberware/sqi/internal/loadtest/client"
	"github.com/uberware/sqi/internal/loadtest/scenario"
	"github.com/uberware/sqi/internal/loadtest/target"
	"github.com/uberware/sqi/internal/ws"
)

// Subscriptions a WebSocket client can ask for in scenario.WSSpec.Subscribe.
// SubJobs and SubWorkers are subscribed as the hub subjects of the same name.
const (
	SubJobs        = ws.SubjectJobs
	SubWorkers     = ws.SubjectWorkers
	SubOwnJobTasks = "own-job-tasks"
	SubOwnTaskLogs = "own-task-logs"
)

const (
	// pollPageSize is the page size of the list endpoints a poller hits.
	pollPageSize = 50
	// ownJobWindow is how many of the most recent accepted jobs a client picks
	// its own job from.
	ownJobWindow = 20
	// ownRetryEvery is how often a client without its own job looks for one.
	ownRetryEvery = 500 * time.Millisecond
	// reconnectDelay is the pause before a lost connection is redialed.
	reconnectDelay = time.Second
	// maxParallelDial bounds the WebSocket dials in progress at once, so
	// clients started together connect gradually.
	maxParallelDial = 64
)

var standardSubscriptions = []string{SubJobs, SubWorkers, SubOwnJobTasks, SubOwnTaskLogs}

// WSStream is the part of a WebSocket connection a UI client uses.
// *client.WSConn implements it.
type WSStream interface {
	Subscribe(ctx context.Context, subject string, sinceSeq uint64) (replayGap bool, err error)
	Next(ctx context.Context) (ws.Envelope, error)
	Close() error
}

// DialFunc opens a WebSocket to the server at baseURL.
type DialFunc func(ctx context.Context, baseURL, apiKey string) (WSStream, error)

// dialWith returns a DialFunc that dials with hc, so the WebSocket trusts the
// same CA as the REST client.
func dialWith(hc *http.Client) DialFunc {
	return func(ctx context.Context, baseURL, apiKey string) (WSStream, error) {
		c, err := client.DialWS(ctx, baseURL, apiKey, client.WithWSHTTPClient(hc))
		if err != nil {
			return nil, err
		}
		return c, nil
	}
}

// UIClients is the read-side load: WebSocket subscribers and REST pollers,
// the way browsers and scripts watch a farm. WebSocket clients speak the real
// protocol, drain their connection continuously, measure the lag between a
// push's own timestamp and its arrival, and count holes in the server's
// per-subject sequence numbers as drops. Failures are counted in
// Metrics.WSErrors and Metrics.RESTErrors, never hidden.
type UIClients struct {
	baseURL, apiKey string
	spec            scenario.ClientsSpec
	jobs            *JobLedger
	m               *Metrics

	c      *client.Client
	farmID string
	dial   DialFunc
	rng    *syncRand
	// retryDelay is the wait before a lost connection is redialed.
	retryDelay time.Duration
}

// UIOption configures NewUIClients.
type UIOption func(*UIClients)

// WithDial replaces the WebSocket dialer (tests).
func WithDial(d DialFunc) UIOption { return func(u *UIClients) { u.dial = d } }

// WithUIRand seeds the clients' random choices; without it a fixed seed is used.
func WithUIRand(r *rand.Rand) UIOption { return func(u *UIClients) { u.rng = newSyncRand(r) } }

// NewUIClients returns UI clients watching t's farm. The pollers and the
// own-job lookups call through c without its retries, because a poller's
// throttled call is an error it counts; the WebSocket dial reuses c's HTTP
// client, so it trusts the same CA.
func NewUIClients(c *client.Client, t target.Target, spec scenario.ClientsSpec, jobs *JobLedger, m *Metrics, opts ...UIOption) *UIClients {
	u := &UIClients{
		baseURL: t.HTTPURL(), apiKey: t.APIKey(), spec: spec, jobs: jobs, m: m,
		c:          c.WithoutRetry(),
		farmID:     t.FarmID(),
		rng:        newSyncRand(nil),
		retryDelay: reconnectDelay,
	}
	for _, o := range opts {
		o(u)
	}
	if u.dial == nil {
		u.dial = dialWith(u.c.HTTPClient())
	}
	return u
}

// Run starts every client and returns once ctx has ended and all of them have
// stopped. It fails up front only for an unknown subscription or endpoint.
func (u *UIClients) Run(ctx context.Context) error {
	subs, err := chooseNames("subscription", u.spec.WebSocket.Subscribe, standardSubscriptions)
	if err != nil {
		return err
	}
	endpoints, err := chooseNames("endpoint", u.spec.RESTPollers.Endpoints, StandardEndpoints)
	if err != nil {
		return err
	}

	// Each goroutine gets its own generator, drawn here in order, so the
	// choices a run makes do not depend on goroutine scheduling.
	dialSem := make(chan struct{}, maxParallelDial)
	var wg sync.WaitGroup
	for range max(u.spec.WebSocket.Count, 0) {
		rng := u.rng.child()
		wg.Go(func() { u.wsClient(ctx, rng, subs, dialSem) })
	}
	for range max(u.spec.RESTPollers.Count, 0) {
		rng := u.rng.child()
		wg.Go(func() { u.poller(ctx, rng, endpoints) })
	}
	wg.Wait()
	return nil
}

// chooseNames validates names against known, and returns known when names is
// empty.
func chooseNames(kind string, names, known []string) ([]string, error) {
	if len(names) == 0 {
		return known, nil
	}
	for _, n := range names {
		if !slices.Contains(known, n) {
			return nil, fmt.Errorf("driver: unknown %s %q (known: %v)", kind, n, known)
		}
	}
	return names, nil
}

// ── WebSocket clients ────────────────────────────────────────────────────────

// noReplay is the since_seq that subscribes without replaying the hub's
// buffered pushes (the hub treats it as past every sequence number). A client
// that has seen nothing on a subject asks for it: the buffer holds up to 256
// old pushes, which the hub's 64-slot queue for each client would drop, and
// they would show up as drops and as lag that never happened.
const noReplay = ^uint64(0)

// maxTrackedHoles bounds the missing sequence numbers remembered per subject.
const maxTrackedHoles = 1024

// subjectSeqs is the sequence state of one subject.
type subjectSeqs struct {
	last    uint64
	missing map[uint64]struct{}

	// pending is set while a resubscription from last awaits its ack.
	// pendingDrops and pendingMax are the drops counted and the highest seq
	// seen meanwhile, so a replay gap in the ack can take them back.
	pending      bool
	pendingDrops int64
	pendingMax   uint64
}

// seqTracker finds holes in the per-subject sequence numbers a client sees.
// It is safe for concurrent use.
type seqTracker struct {
	mu    sync.Mutex
	state map[string]*subjectSeqs
}

func newSeqTracker() *seqTracker { return &seqTracker{state: map[string]*subjectSeqs{}} }

func (t *seqTracker) get(subject string) *subjectSeqs {
	st := t.state[subject]
	if st == nil {
		st = &subjectSeqs{missing: map[uint64]struct{}{}}
		t.state[subject] = st
	}
	return st
}

// subscribeCursor returns the since_seq a new connection should subscribe to
// subject with: noReplay for a subject never seen, else the last sequence
// number seen, so the server replays only what the client missed. Call
// subscribed with the ack.
func (t *seqTracker) subscribeCursor(subject string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.get(subject)
	st.pending, st.pendingDrops, st.pendingMax = false, 0, 0
	if st.last == 0 {
		return noReplay
	}
	st.pending = true
	return st.last
}

// subscribed records the ack of the subscription subscribeCursor started and
// returns the change in the number of missed pushes. When the server reports
// a replay gap (it restarted, changed leader or dropped the subject's
// buffer), its seqs no longer continue from the cursor: the drops counted
// since the subscribe went out measure that jump, not lost pushes, so they
// are taken back and the highest seq seen meanwhile becomes the baseline (or
// the next push does, if none was seen). The ack does not say why there is a
// gap, so pushes that did leave the buffer while the client was away (more
// than 256 on the subject) are taken back too: ws.drops counts pushes dropped
// to a connected client, not those missed across a reconnect.
func (t *seqTracker) subscribed(subject string, replayGap bool) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.get(subject)
	if !st.pending {
		return 0
	}
	correction := -st.pendingDrops
	st.pending, st.pendingDrops = false, 0
	if !replayGap {
		return 0
	}
	st.last = st.pendingMax
	clear(st.missing)
	return correction
}

// observe records seq as received on subject and returns the change in the
// number of missed pushes: positive for a hole it opens, -1 for a late push
// that fills one, 0 otherwise. The first push on a subject sets the baseline:
// the server numbers a subject across every client, so a late subscriber starts
// anywhere. The server registers a subscription before it replays, so a live
// push can arrive ahead of replayed ones; the replayed ones then fill the hole
// the live one opened, and the net count is zero.
func (t *seqTracker) observe(subject string, seq uint64) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.get(subject)
	delta := st.record(seq)
	if st.pending {
		st.pendingDrops += delta
		st.pendingMax = max(st.pendingMax, seq)
	}
	return delta
}

// record is observe for one subject's state.
func (st *subjectSeqs) record(seq uint64) int64 {
	switch {
	case st.last == 0:
		st.last = seq
		return 0
	case seq > st.last:
		gap := seq - st.last - 1
		if gap > 0 && gap <= maxTrackedHoles && len(st.missing)+int(gap) <= maxTrackedHoles {
			for m := st.last + 1; m < seq; m++ {
				st.missing[m] = struct{}{}
			}
		}
		st.last = seq
		return safeInt64(gap)
	}
	if _, ok := st.missing[seq]; ok {
		delete(st.missing, seq)
		return -1
	}
	return 0
}

// wsState is what one UI client keeps across reconnects.
type wsState struct {
	seqs *seqTracker

	mu       sync.Mutex
	subjects []string // subscribed on every connection, in order
	ownJob   bool
	ownTask  bool
	// replayCutoff is, per resubscribed subject, the time the resubscription
	// was sent: a push whose own timestamp is older was buffered before it, so
	// it is a replay, and its age says nothing about the server's latency.
	replayCutoff map[string]time.Time
}

func (s *wsState) setCutoff(subject string, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayCutoff == nil {
		s.replayCutoff = map[string]time.Time{}
	}
	s.replayCutoff[subject] = t
}

func (s *wsState) cutoff(subject string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replayCutoff[subject]
}

func (s *wsState) add(subject string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.subjects, subject) {
		s.subjects = append(s.subjects, subject)
	}
}

func (s *wsState) snapshot() (subjects []string, ownJob, ownTask bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.subjects), s.ownJob, s.ownTask
}

// wsClient keeps one connection alive for the life of the run, redialing with
// a pause after each loss. A lost connection counts in WSErrors.
func (u *UIClients) wsClient(ctx context.Context, rng *rand.Rand, subs []string, dialSem chan struct{}) {
	st := &wsState{seqs: newSeqTracker()}
	for _, s := range subs {
		switch s {
		case SubJobs, SubWorkers:
			st.add(s)
		}
	}
	for ctx.Err() == nil {
		err := u.wsSession(ctx, rng, st, subs, dialSem)
		if ctx.Err() != nil {
			return
		}
		u.m.WSErrors.Add(1)
		_ = err // the count is the record; a log line per error would flood the output with many clients
		if !sleep.For(ctx, u.retryDelay) {
			return
		}
	}
}

// wsSession is one connection: dial, subscribe, drain until it breaks or ctx
// ends. The drain starts before the first subscribe, because the connection's
// reader stalls (no pongs, no acks) once its inbox is full.
func (u *UIClients) wsSession(ctx context.Context, rng *rand.Rand, st *wsState, subs []string, dialSem chan struct{}) error {
	conn, err := u.dialLimited(ctx, dialSem)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	drained := make(chan error, 1)
	go func() { drained <- u.drain(ctx, conn, st) }()

	known, _, _ := st.snapshot()
	for _, subject := range known {
		since := st.seqs.subscribeCursor(subject)
		if since != noReplay {
			st.setCutoff(subject, time.Now())
		}
		if err := u.subscribe(ctx, conn, st, subject, since); err != nil {
			cancel()
			<-drained
			return err
		}
	}

	if !wantsOwn(subs) {
		return <-drained
	}
	tick := time.NewTicker(ownRetryEvery)
	defer tick.Stop()
	for {
		select {
		case err := <-drained:
			return err
		case <-ctx.Done():
			return <-drained
		case <-tick.C:
			if err := u.subscribeOwn(ctx, conn, rng, st, subs); err != nil {
				cancel()
				<-drained
				return err
			}
		}
	}
}

func (u *UIClients) dialLimited(ctx context.Context, sem chan struct{}) (WSStream, error) {
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-sem }()
	return u.dial(ctx, u.baseURL, u.apiKey)
}

func wantsOwn(subs []string) bool {
	return slices.Contains(subs, SubOwnJobTasks) || slices.Contains(subs, SubOwnTaskLogs)
}

// subscribeOwn subscribes to the task updates of a recently accepted job and
// to the logs of one of its tasks, once each, as soon as a job exists. A
// failed lookup is retried on the next tick; a failed subscribe ends the
// session.
func (u *UIClients) subscribeOwn(ctx context.Context, conn WSStream, rng *rand.Rand, st *wsState, subs []string) error {
	_, haveJob, haveTask := st.snapshot()
	wantJob := slices.Contains(subs, SubOwnJobTasks) && !haveJob
	wantTask := slices.Contains(subs, SubOwnTaskLogs) && !haveTask
	if !wantJob && !wantTask {
		return nil
	}
	recent := u.jobs.Recent(ownJobWindow)
	if len(recent) == 0 {
		return nil
	}
	job := recent[rng.IntN(len(recent))]

	if wantJob {
		subject := fmt.Sprintf(ws.SubjectJobTasksFmt, job.ID)
		if err := u.subscribe(ctx, conn, st, subject, st.seqs.subscribeCursor(subject)); err != nil {
			return err
		}
		st.add(subject)
		st.mu.Lock()
		st.ownJob = true
		st.mu.Unlock()
	}
	if wantTask {
		tasks, err := u.c.ListTasks(ctx, job.ID, 1, 0)
		if err != nil {
			return nil //nolint:nilerr // a failed lookup is retried on the next tick
		}
		if len(tasks.Items) == 0 {
			return nil
		}
		subject := fmt.Sprintf(ws.SubjectTaskLogsFmt, tasks.Items[0].ID)
		if err := u.subscribe(ctx, conn, st, subject, st.seqs.subscribeCursor(subject)); err != nil {
			return err
		}
		st.add(subject)
		st.mu.Lock()
		st.ownTask = true
		st.mu.Unlock()
	}
	return nil
}

// subscribe subscribes conn to subject from since and hands the ack's replay
// gap to the seq tracker, which may correct the drop count.
func (u *UIClients) subscribe(ctx context.Context, conn WSStream, st *wsState, subject string, since uint64) error {
	gap, err := conn.Subscribe(ctx, subject, since)
	if err != nil {
		return err
	}
	if delta := st.seqs.subscribed(subject, gap); delta != 0 {
		u.m.WSDrops.Add(delta)
	}
	return nil
}

// drain reads pushes until the connection ends or ctx does.
func (u *UIClients) drain(ctx context.Context, conn WSStream, st *wsState) error {
	for {
		env, err := conn.Next(ctx)
		if err != nil {
			return err
		}
		u.observe(env, st)
	}
}

// observe accounts for one received envelope.
func (u *UIClients) observe(env ws.Envelope, st *wsState) {
	switch env.Type {
	case ws.TypePush:
	case ws.TypeError:
		u.m.WSErrors.Add(1)
		return
	default:
		return
	}
	u.m.WSEvents.Add(1)
	if delta := st.seqs.observe(env.Subject, env.Seq); delta != 0 {
		u.m.WSDrops.Add(delta)
	}
	if env.Subject == ws.SubjectWorkers {
		return // worker status pushes carry no event time
	}
	if ts := eventTime(env.Payload); !ts.IsZero() && !ts.Before(st.cutoff(env.Subject)) {
		if lag := time.Since(ts); lag >= 0 {
			u.m.WSLag.Record(lag)
		} else {
			u.m.WSLagNegative.Add(1)
		}
	}
}

func safeInt64(v uint64) int64 {
	const maxInt64 = 1<<63 - 1
	if v > maxInt64 {
		return maxInt64
	}
	return int64(v)
}

// Keys of the event time in push payloads: updated_at in job and task
// updates, at in log chunks.
var (
	updatedAtKey = []byte(`"updated_at":"`)
	atKey        = []byte(`"at":"`)
)

// eventTime returns the server-side time a push payload carries, or zero for a
// payload with none. It finds the key in the payload's bytes rather than
// decoding it a second time: a quote inside a JSON string is escaped, so a
// key's bytes cannot occur inside a value, and the hub writes the time last,
// so the search from the end finds it at once even after a long log chunk.
func eventTime(payload []byte) time.Time {
	for _, key := range [][]byte{atKey, updatedAtKey} {
		i := bytes.LastIndex(payload, key)
		if i < 0 {
			continue
		}
		v, _, ok := bytes.Cut(payload[i+len(key):], []byte(`"`))
		if !ok {
			return time.Time{}
		}
		ts, err := time.Parse(time.RFC3339Nano, string(v))
		if err != nil {
			return time.Time{}
		}
		return ts
	}
	return time.Time{}
}

// ── REST pollers ─────────────────────────────────────────────────────────────

// poller hits each endpoint once per interval until ctx ends. Its first round
// is offset by a random fraction of the interval so pollers do not arrive in
// step. A round that takes longer than the interval delays the next one: a
// poller is a client, and does not queue requests behind a slow server.
func (u *UIClients) poller(ctx context.Context, rng *rand.Rand, endpoints []string) {
	interval := u.spec.RESTPollers.Interval.Duration
	if interval <= 0 {
		return
	}
	if !sleep.For(ctx, time.Duration(rng.Float64()*float64(interval))) {
		return
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		for _, name := range endpoints {
			u.pollOnce(ctx, rng, name)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// pollOnce makes one call to endpoint name and records it. An endpoint that
// needs a job is skipped until one has been accepted.
func (u *UIClients) pollOnce(ctx context.Context, rng *rand.Rand, name string) {
	var call func(context.Context) error
	switch name {
	case EndpointJobsList:
		call = func(ctx context.Context) error {
			_, err := u.c.ListJobs(ctx, u.farmID, pollPageSize, 0)
			return err
		}
	case EndpointWorkersList:
		call = func(ctx context.Context) error {
			_, err := u.c.ListWorkers(ctx, u.farmID, pollPageSize, 0)
			return err
		}
	case EndpointJobDetail, EndpointTaskList:
		job, ok := u.jobs.Pick(rng)
		if !ok {
			return
		}
		if name == EndpointJobDetail {
			call = func(ctx context.Context) error {
				_, err := u.c.GetJob(ctx, job.ID)
				return err
			}
		} else {
			call = func(ctx context.Context) error {
				_, err := u.c.ListTasks(ctx, job.ID, pollPageSize, 0)
				return err
			}
		}
	default:
		return
	}
	start := time.Now()
	err := call(ctx)
	elapsed := time.Since(start)
	switch {
	case err == nil:
		u.m.REST[name].Record(elapsed)
	case ctx.Err() == nil:
		u.m.RESTErrors.Add(1)
	}
}

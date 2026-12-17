// SPDX-License-Identifier: AGPL-3.0-or-later

package ws

// Unit tests for [Hub].
//
// These tests exercise the Hub directly without any HTTP or WebSocket
// machinery, using the Hub's own Register/Subscribe/Deregister/Notify* API as
// the "fake bus".  The goal is to cover:
//
//   - Client registration and idempotent re-registration.
//   - Subscribe validation (unknown subjects, unregistered clients).
//   - Fan-out delivery to subscribed clients.
//   - Backpressure: events dropped silently when a client's send buffer is full.
//   - Unsubscribe stops future deliveries.
//   - Deregister removes the client from all subscriptions and closes its channel.
//   - Ring-buffer replay via sinceSeq.
//   - NotifyTask fans to both SubjectJobs and the per-job tasks subject.
//   - Concurrent fan-out is race-free (run with -race).
//   - subjectRing.since edge cases.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ── helpers ───────────────────────────────────────────────────────────────────

func newTestHub() *Hub {
	return NewHub(slog.New(slog.DiscardHandler), HubOptions{})
}

// drainOrTimeout reads one Envelope from ch within d. Returns (env, true) on
// success or (zero, false) on timeout or closed channel.
func drainOrTimeout(ch <-chan Envelope, d time.Duration) (Envelope, bool) {
	select {
	case env, ok := <-ch:
		if !ok {
			return Envelope{}, false
		}
		return env, true
	case <-time.After(d):
		return Envelope{}, false
	}
}

// drainAll drains all immediately available envelopes from ch without blocking.
// Uses a select/default loop so it is safe to call while other goroutines may
// still be writing to the same channel.
func drainAll(ch chan Envelope) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// fakeClock is a settable clock for hubs built with newHub.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClockedHub(clk *fakeClock) *Hub {
	return newHub(slog.New(slog.DiscardHandler), HubOptions{}, clk.now)
}

// replaySeqs subscribes a fresh client to subject with since_seq 0 and returns
// the Seq of every envelope replayed to it, oldest first.
func replaySeqs(t *testing.T, h *Hub, clientID, subject string) []uint64 {
	t.Helper()
	ch := h.Register(clientID, Scope{All: true})
	if err := h.Subscribe(clientID, subject, 0); err != nil {
		t.Fatalf("subscribe %s: %v", subject, err)
	}
	var seqs []uint64
	for {
		select {
		case env := <-ch:
			seqs = append(seqs, env.Seq)
			continue
		default:
		}
		return seqs
	}
}

// ringSeqs returns the Seq of every envelope buffered for subject, oldest
// first, or nil when the subject has no ring. It reads the ring directly
// because a client's send buffer (clientSendBuf) holds fewer envelopes than a
// ring.
func ringSeqs(h *Hub, subject string) []uint64 {
	h.mu.RLock()
	r := h.rings[subject]
	h.mu.RUnlock()
	if r == nil {
		return nil
	}
	var seqs []uint64
	for _, env := range r.since(0) {
		seqs = append(seqs, env.Seq)
	}
	return seqs
}

// ── subscription cap ──────────────────────────────────────────────────────────

func newCappedHub(n int) *Hub {
	return NewHub(slog.New(slog.DiscardHandler), HubOptions{MaxSubscriptions: n})
}

// subscribeAll registers clientID and subscribes it to every subject, failing
// the test on the first error.
func subscribeAll(t *testing.T, h *Hub, clientID string, subjects ...string) {
	t.Helper()
	h.Register(clientID, Scope{All: true})
	for _, s := range subjects {
		if err := h.Subscribe(clientID, s, noReplaySeq); err != nil {
			t.Fatalf("subscribe %s: %v", s, err)
		}
	}
}

func TestHub_Join_RefusesPastMaxSubscriptions(t *testing.T) {
	h := newCappedHub(2)
	subscribeAll(t, h, "c1", "tasks/a/logs", "tasks/b/logs")

	err := h.Subscribe("c1", "tasks/c/logs", noReplaySeq)
	if !errors.Is(err, ErrTooManySubscriptions) {
		t.Fatalf("third subject: err = %v, want ErrTooManySubscriptions", err)
	}
	const want = "too many subscriptions: a connection may hold at most 2 (http.websocket.max_subscriptions); unsubscribe from one first"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
	h.mu.RLock()
	_, hasRing := h.rings["tasks/c/logs"]
	members := h.subs["tasks/c/logs"]
	h.mu.RUnlock()
	if hasRing {
		t.Error("a refused subscribe created a ring")
	}
	if members != nil {
		t.Error("a refused subscribe created a subscription set")
	}
}

func TestHub_Join_ResubscribeAtCapAllowed(t *testing.T) {
	h := newCappedHub(2)
	subscribeAll(t, h, "c1", SubjectJobs, SubjectWorkers)
	if err := h.Subscribe("c1", SubjectJobs, noReplaySeq); err != nil {
		t.Fatalf("re-subscribe to a held subject at the cap: %v", err)
	}
}

func TestHub_Join_InvalidSubjectAtCapIsUnrecognized(t *testing.T) {
	h := newCappedHub(1)
	subscribeAll(t, h, "c1", SubjectJobs)
	_, err := h.Join("c1", "nope", noReplaySeq)
	if err == nil || errors.Is(err, ErrTooManySubscriptions) || !strings.Contains(err.Error(), "unrecognized subject") {
		t.Fatalf("invalid subject at the cap: err = %v, want the unrecognized-subject error", err)
	}
}

func TestHub_Unsubscribe_FreesASlot(t *testing.T) {
	h := newCappedHub(1)
	subscribeAll(t, h, "c1", SubjectJobs)
	if err := h.Subscribe("c1", SubjectWorkers, noReplaySeq); !errors.Is(err, ErrTooManySubscriptions) {
		t.Fatalf("second subject: err = %v, want ErrTooManySubscriptions", err)
	}
	h.Unsubscribe("c1", SubjectJobs)
	if err := h.Subscribe("c1", SubjectWorkers, noReplaySeq); err != nil {
		t.Fatalf("after unsubscribing: %v", err)
	}
}

func TestHub_Unsubscribe_UnheldSubjectFreesNothing(t *testing.T) {
	h := newCappedHub(1)
	subscribeAll(t, h, "c1", SubjectJobs)
	h.Unsubscribe("c1", SubjectWorkers)
	if err := h.Subscribe("c1", SubjectDiagnostics, noReplaySeq); !errors.Is(err, ErrTooManySubscriptions) {
		t.Fatalf("err = %v, want ErrTooManySubscriptions", err)
	}
}

func TestHub_Join_CapIsPerClient(t *testing.T) {
	h := newCappedHub(1)
	subscribeAll(t, h, "a", SubjectJobs)
	subscribeAll(t, h, "b", SubjectJobs)
}

func TestHub_Join_ZeroMaxSubscriptionsIsUnlimited(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	for i := range 200 {
		if err := h.Subscribe("c1", fmt.Sprintf("tasks/t%d/logs", i), noReplaySeq); err != nil {
			t.Fatalf("subject %d: %v", i, err)
		}
	}
}

// ringCount returns how many replay rings h holds.
func ringCount(h *Hub) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.rings)
}

// TestHub_Unsubscribe_ChurnLeavesNoRings pins that a client cycling
// subscribe/unsubscribe over subjects nothing writes to leaves no rings
// behind: the cap bounds what a connection holds, and an empty ring with no
// subscriber holds nothing a later subscriber could replay.
func TestHub_Unsubscribe_ChurnLeavesNoRings(t *testing.T) {
	h := newCappedHub(1)
	h.Register("c1", Scope{All: true})
	for i := range 1000 {
		subject := fmt.Sprintf("tasks/t%d/logs", i)
		if err := h.Subscribe("c1", subject, noReplaySeq); err != nil {
			t.Fatalf("subscribe %s: %v", subject, err)
		}
		h.Unsubscribe("c1", subject)
	}
	if n := ringCount(h); n != 0 {
		t.Fatalf("rings after 1000 subscribe/unsubscribe pairs = %d, want 0", n)
	}
}

// TestHub_Deregister_ChurnLeavesNoRings is the same for clients that
// subscribe and then disconnect.
func TestHub_Deregister_ChurnLeavesNoRings(t *testing.T) {
	h := newCappedHub(64)
	for c := range 20 {
		id := fmt.Sprintf("c%d", c)
		h.Register(id, Scope{All: true})
		for i := range 64 {
			if err := h.Subscribe(id, fmt.Sprintf("tasks/%s-%d/logs", id, i), noReplaySeq); err != nil {
				t.Fatalf("subscribe: %v", err)
			}
		}
		h.Deregister(id)
	}
	if n := ringCount(h); n != 0 {
		t.Fatalf("rings after 20 clients each held 64 subjects and left = %d, want 0", n)
	}
}

// TestHub_Unsubscribe_KeepsWrittenRing pins that a ring holding pushes
// survives its last subscriber leaving, so a client that resubscribes (or
// reconnects) still replays from its cursor; only the idle sweep drops it.
func TestHub_Unsubscribe_KeepsWrittenRing(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	subject := "tasks/t1/logs"
	if err := h.Subscribe("c1", subject, noReplaySeq); err != nil {
		t.Fatal(err)
	}
	h.NotifyLog(LogEvent{TaskID: "t1", SeqNum: 1, Stream: "stdout", Data: "kept\n"})
	h.Unsubscribe("c1", subject)
	h.Deregister("c1")
	if got := ringSeqs(h, subject); len(got) != 1 {
		t.Fatalf("ring seqs after the last subscriber left = %v, want the one push kept", got)
	}
}

// TestHub_Unsubscribe_KeepsRingWithOtherSubscribers pins that an empty ring
// another client still holds is not dropped from under it.
func TestHub_Unsubscribe_KeepsRingWithOtherSubscribers(t *testing.T) {
	h := newTestHub()
	subscribeAll(t, h, "a", SubjectWorkers)
	subscribeAll(t, h, "b", SubjectWorkers)
	h.Unsubscribe("a", SubjectWorkers)
	h.Deregister("a")
	if n := ringCount(h); n != 1 {
		t.Fatalf("rings = %d, want the one b still holds", n)
	}
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})
	ch := h.Register("b", Scope{All: true}) // idempotent: b's existing channel
	if _, ok := drainOrTimeout(ch, time.Second); !ok {
		t.Fatal("b got no push on the ring it still holds")
	}
}

// ── registration ──────────────────────────────────────────────────────────────

func TestHub_RegisterDeregister(t *testing.T) {
	h := newTestHub()
	const id = "client-1"

	ch := h.Register(id, Scope{All: true})
	if ch == nil {
		t.Fatal("Register returned nil channel")
	}

	// Second call is idempotent: same channel is returned.
	if got := h.Register(id, Scope{All: true}); got != ch {
		t.Fatal("second Register returned a different channel")
	}

	// Deregister closes the channel.
	h.Deregister(id)
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("channel should be closed after Deregister but received a value")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("channel was not closed after Deregister")
	}

	// Deregister is idempotent — must not panic.
	h.Deregister(id)
}

// ── subscribe validation ──────────────────────────────────────────────────────

func TestHub_Subscribe_InvalidSubject(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})

	if err := h.Subscribe("c1", "bad/subject", 0); err == nil {
		t.Fatal("expected error for unrecognized subject, got nil")
	}
}

func TestHub_Subscribe_UnregisteredClient(t *testing.T) {
	h := newTestHub()

	if err := h.Subscribe("not-registered", SubjectJobs, 0); err == nil {
		t.Fatal("expected error for unregistered client, got nil")
	}
}

func TestHub_Subscribe_ValidSubjects(t *testing.T) {
	cases := []string{
		SubjectJobs,
		SubjectWorkers,
		fmt.Sprintf(SubjectJobTasksFmt, "job-123"),
		fmt.Sprintf(SubjectTaskLogsFmt, "task-456"),
	}
	for _, subj := range cases {
		t.Run(subj, func(t *testing.T) {
			h := newTestHub()
			h.Register("c1", Scope{All: true})
			if err := h.Subscribe("c1", subj, 0); err != nil {
				t.Fatalf("unexpected error for subject %q: %v", subj, err)
			}
		})
	}
}

// ── fan-out delivery ──────────────────────────────────────────────────────────

func TestHub_NotifyJob_FansToSubscribersOnly(t *testing.T) {
	h := newTestHub()
	jobsCh := h.Register("jobs-client", Scope{All: true})
	workersCh := h.Register("workers-client", Scope{All: true})

	if err := h.Subscribe("jobs-client", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe jobs-client: %v", err)
	}
	if err := h.Subscribe("workers-client", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe workers-client: %v", err)
	}

	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})

	// jobs-client must receive the push.
	env, ok := drainOrTimeout(jobsCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("jobs-client did not receive push from NotifyJob")
	}
	if env.Type != TypePush {
		t.Fatalf("expected TypePush, got %q", env.Type)
	}
	if env.Subject != SubjectJobs {
		t.Fatalf("expected subject %q, got %q", SubjectJobs, env.Subject)
	}
	if env.Seq == 0 {
		t.Fatal("expected non-zero Seq on push")
	}

	// workers-client must not receive a jobs push.
	select {
	case msg := <-workersCh:
		t.Fatalf("workers-client unexpectedly received message (subject=%q)", msg.Subject)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestHub_NotifyJob_CarriesChange pins that an estimate-only event says so on
// the wire, so a list that patches status from job events can refetch instead
// of re-applying a status that did not change, and that a status change
// carries no change key.
func TestHub_NotifyJob_CarriesChange(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c", Scope{All: true})
	if err := h.Subscribe("c", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	for _, tt := range []struct {
		change, want string
	}{
		{JobChangeEstimate, `"change":"estimate"`},
		{"", ""},
	} {
		h.NotifyJob(JobEvent{JobID: "j1", Status: "running", Change: tt.change})
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatalf("change %q: no push", tt.change)
		}
		got := string(env.Payload)
		if tt.want != "" && !strings.Contains(got, tt.want) {
			t.Errorf("payload %s lacks %s", got, tt.want)
		}
		if tt.want == "" && strings.Contains(got, `"change"`) {
			t.Errorf("status-change payload %s carries a change key", got)
		}
	}
}

// TestHub_NotifyJob_FallsBackToOwnerCacheWhenEventOwnerEmpty pins the owner
// fallback for job events: most NotifyJob call sites leave JobEvent.Owner
// empty. Without a fallback to the owner cache (the same one NotifyTask uses)
// a scoped client's own job-status events would be dropped by Scope.allows,
// because env.owner == "" matches no real username.
func TestHub_NotifyJob_FallsBackToOwnerCacheWhenEventOwnerEmpty(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler), HubOptions{
		OwnerScoping: true,
		JobOwner: func(jobID string) (string, error) {
			if jobID == "job-1" {
				return "alice", nil
			}
			return "", nil
		},
	})

	ch := h.Register("c1", Scope{Owner: "alice"})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// JobEvent.Owner left empty: only the injected resolver knows job-1
	// belongs to alice, as at most real call sites.
	h.NotifyJob(JobEvent{JobID: "job-1", Status: "running"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("scoped client did not receive NotifyJob push for its own job " +
			"when JobEvent.Owner was empty and only the resolver knew the owner")
	}
	var push JobSummaryPush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatalf("unmarshal push: %v", err)
	}
	if push.JobID != "job-1" {
		t.Fatalf("job_id = %q, want %q", push.JobID, "job-1")
	}
}

func TestHub_NotifyTask_FansToJobsAndTaskSubject(t *testing.T) {
	h := newTestHub()
	const jobID = "job-abc"
	taskSubject := fmt.Sprintf(SubjectJobTasksFmt, jobID)

	jobsCh := h.Register("c-jobs", Scope{All: true})
	taskCh := h.Register("c-tasks", Scope{All: true})

	if err := h.Subscribe("c-jobs", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe jobs: %v", err)
	}
	if err := h.Subscribe("c-tasks", taskSubject, 0); err != nil {
		t.Fatalf("subscribe tasks: %v", err)
	}

	h.NotifyTask(TaskEvent{JobID: jobID, TaskID: "t1", Status: "running"})

	// Both subjects should receive a push.
	env, ok := drainOrTimeout(jobsCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("jobs subscriber did not receive NotifyTask push")
	}
	if env.Subject != SubjectJobs {
		t.Fatalf("jobs subscriber: expected subject %q, got %q", SubjectJobs, env.Subject)
	}

	env, ok = drainOrTimeout(taskCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("tasks subscriber did not receive NotifyTask push")
	}
	if env.Subject != taskSubject {
		t.Fatalf("tasks subscriber: expected subject %q, got %q", taskSubject, env.Subject)
	}
}

// The SubjectJobs push emitted by NotifyTask must carry the task_id so list
// subscribers can distinguish a task-level event from a job-status event and
// apply task-count deltas. Without it, the web JobList misclassifies the event
// as a job-status change, re-rendering the row without updating progress.
func TestHub_NotifyTask_JobsPushCarriesTaskID(t *testing.T) {
	h := newTestHub()
	const jobID, taskID = "job-abc", "t1"

	jobsCh := h.Register("c-jobs", Scope{All: true})
	if err := h.Subscribe("c-jobs", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe jobs: %v", err)
	}

	h.NotifyTask(TaskEvent{JobID: jobID, TaskID: taskID, Status: "running"})

	env, ok := drainOrTimeout(jobsCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("jobs subscriber did not receive NotifyTask push")
	}

	var push JobSummaryPush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if push.TaskID != taskID {
		t.Fatalf("expected task_id %q in jobs push, got %q", taskID, push.TaskID)
	}
	if push.JobID != jobID {
		t.Fatalf("expected job_id %q, got %q", jobID, push.JobID)
	}
	if push.Status != "running" {
		t.Fatalf("expected status %q, got %q", "running", push.Status)
	}
}

// The per-job task-update push emitted by NotifyTask must carry the
// unschedulable reason so the web client can render/clear the "unschedulable"
// badge without a separate fetch.
func TestHub_NotifyTask_TaskPushCarriesUnschedulableReason(t *testing.T) {
	h := newTestHub()
	const jobID, taskID = "job-abc", "t1"
	taskSubject := fmt.Sprintf(SubjectJobTasksFmt, jobID)

	taskCh := h.Register("c-tasks", Scope{All: true})
	if err := h.Subscribe("c-tasks", taskSubject, 0); err != nil {
		t.Fatalf("subscribe tasks: %v", err)
	}

	h.NotifyTask(TaskEvent{
		JobID:               jobID,
		TaskID:              taskID,
		Status:              "ready",
		UnschedulableReason: "no online workers",
	})

	env, ok := drainOrTimeout(taskCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("tasks subscriber did not receive NotifyTask push")
	}

	var push TaskUpdatePush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if push.UnschedulableReason != "no online workers" {
		t.Fatalf("expected unschedulable_reason %q, got %q", "no online workers", push.UnschedulableReason)
	}
}

// NotifyTask's SubjectJobs push must be buffered in the ring even when nobody
// is subscribed at emit time, matching NotifyJob's behavior; otherwise
// SubjectJobs replay history would be complete for job-status events but
// incomplete for task-summary events emitted while nobody was subscribed.
//
// The guarantee holds with auth on, so a scoped client that subscribes
// moments after the event can still replay it. With auth off (no owner
// resolver) the hub falls back to the watched guard to keep the
// zero-subscriber hot path cheap (see
// TestHub_NotifyJob_AuthOff_NoSubscribers_RingsNothing), so this test needs a
// hub with an owner resolver, unlike the plain newTestHub() used elsewhere.
func TestHub_NotifyTask_JobsPushBuffersInRingWithoutSubscribers(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler), HubOptions{
		OwnerScoping: true,
		JobOwner:     func(string) (string, error) { return "owner", nil },
	})

	// Fire with no active SubjectJobs subscribers.
	h.NotifyTask(TaskEvent{JobID: "job-no-sub", TaskID: "t1", Status: "running"})

	// Late subscriber with since_seq=0 must receive the buffered push as replay.
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive replayed SubjectJobs push after late subscribe with since_seq=0")
	}
	if env.Subject != SubjectJobs {
		t.Fatalf("expected subject %q, got %q", SubjectJobs, env.Subject)
	}
}

// TestHub_NotifyJob_AuthOff_NoSubscribers_RingsNothing pins that with auth
// disabled (HubOptions{} — no owner scoping, same as newTestHub()) and zero
// connected clients, NotifyJob and NotifyTask do not populate the SubjectJobs
// ring at all — the watched guard. A late subscriber with since_seq: 0
// (what web/src/ws/client.ts always sends) must therefore replay nothing, not
// the events that fired before it connected: 5 NotifyJob + 5 NotifyTask calls
// with nobody connected produce 0 replayed envelopes for the first-ever
// subscriber, not 10.
func TestHub_NotifyJob_AuthOff_NoSubscribers_RingsNothing(t *testing.T) {
	h := newTestHub() // HubOptions{} — no owner scoping, i.e. auth off

	for i := range 5 {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "pending"})
		h.NotifyTask(TaskEvent{JobID: fmt.Sprintf("j%d", i), TaskID: fmt.Sprintf("t%d", i), Status: "running"})
	}

	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if env, ok := drainOrTimeout(ch, 100*time.Millisecond); ok {
		t.Fatalf("expected no replayed envelopes on an auth-off hub with no prior subscribers, got %+v", env)
	}
}

// TestHub_NotifyJob_AuthOn_NoSubscribers_StillRingsForReplay is the auth-on
// counterpart to TestHub_NotifyJob_AuthOff_NoSubscribers_RingsNothing: when
// the hub has an owner resolver (auth on), NotifyJob and NotifyTask must keep
// ringing the SubjectJobs buffer even with zero clients connected, so a
// scoped client that subscribes moments later can still replay the events.
func TestHub_NotifyJob_AuthOn_NoSubscribers_StillRingsForReplay(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler), HubOptions{
		OwnerScoping: true,
		JobOwner:     func(string) (string, error) { return "owner", nil },
	})

	for i := range 5 {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "pending"})
		h.NotifyTask(TaskEvent{JobID: fmt.Sprintf("j%d", i), TaskID: fmt.Sprintf("t%d", i), Status: "running"})
	}

	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Subscribe replays synchronously (directly into the client's buffered
	// send channel) before it returns, so the buffered count is stable here
	// without needing a timeout-based drain.
	n := 0
	for {
		select {
		case <-ch:
			n++
		default:
			goto done
		}
	}
done:
	if n != 10 {
		t.Fatalf("expected 10 replayed envelopes (5 NotifyJob + 5 NotifyTask) on an auth-on hub, got %d", n)
	}
}

// NotifyJob (a job-status change) must not carry a task_id, so list
// subscribers classify it as a job-status event rather than a task event.
func TestHub_NotifyJob_JobsPushHasNoTaskID(t *testing.T) {
	h := newTestHub()
	jobsCh := h.Register("c-jobs", Scope{All: true})
	if err := h.Subscribe("c-jobs", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe jobs: %v", err)
	}

	h.NotifyJob(JobEvent{JobID: "j1", Status: "completed"})

	env, ok := drainOrTimeout(jobsCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("jobs subscriber did not receive NotifyJob push")
	}

	var push JobSummaryPush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if push.TaskID != "" {
		t.Fatalf("expected no task_id on job-status push, got %q", push.TaskID)
	}
}

func TestHub_NotifyWorker_FansToWorkerSubscribers(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive worker push")
	}
	if env.Subject != SubjectWorkers {
		t.Fatalf("expected subject %q, got %q", SubjectWorkers, env.Subject)
	}
}

func TestHub_NotifyLog_BuffersInRingWithoutSubscribers(t *testing.T) {
	h := newTestHub()
	const taskID = "task-no-sub"
	logSubject := fmt.Sprintf(SubjectTaskLogsFmt, taskID)

	// Fire a log with no active subscribers.
	h.NotifyLog(LogEvent{TaskID: taskID, SeqNum: 1, Stream: "stdout", Data: "buffered\n"})

	// Late subscriber with since_seq=0 must receive the buffered log as replay.
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", logSubject, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive replayed log after late subscribe with since_seq=0")
	}
	if env.Subject != logSubject {
		t.Fatalf("expected subject %q, got %q", logSubject, env.Subject)
	}
}

func TestHub_NotifyLog_FansToLogSubscriber(t *testing.T) {
	h := newTestHub()
	const taskID = "task-xyz"
	logSubject := fmt.Sprintf(SubjectTaskLogsFmt, taskID)

	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", logSubject, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.NotifyLog(LogEvent{TaskID: taskID, SeqNum: 1, Stream: "stdout", Data: "hello\n"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive log push")
	}
	if env.Subject != logSubject {
		t.Fatalf("expected subject %q, got %q", logSubject, env.Subject)
	}
}

// ── backpressure ──────────────────────────────────────────────────────────────

func TestHub_Fanout_DropsWhenClientFull(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Send more events than the channel buffer can hold.
	const n = clientSendBuf + 20
	for i := range n {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "running"})
	}

	// Drain whatever was buffered using a non-blocking loop.  All n sends
	// happened above in a single goroutine with no concurrent reader, so the
	// channel now contains exactly clientSendBuf items (the rest were dropped).
	// We assert an upper bound (≤ clientSendBuf) rather than exact equality so
	// the test remains valid even if the scheduler reorders goroutines.
	count := 0
	for {
		select {
		case <-ch:
			count++
		default:
			goto done
		}
	}
done:
	if count > clientSendBuf {
		t.Fatalf("received %d messages; expected at most %d (send buffer cap)", count, clientSendBuf)
	}
	if count == 0 {
		t.Fatal("no messages delivered; expected up to clientSendBuf messages")
	}
}

// ── unsubscribe ───────────────────────────────────────────────────────────────

func TestHub_Unsubscribe_StopsDelivery(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.Unsubscribe("c1", SubjectJobs)

	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})

	select {
	case <-ch:
		t.Fatal("received push after unsubscribe")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHub_Unsubscribe_Noop_WhenNotSubscribed(t *testing.T) {
	t.Parallel() // no shared state; safe to run concurrently
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	// Must not panic when client is not subscribed.
	h.Unsubscribe("c1", SubjectJobs)
	// Must not panic when client does not exist.
	h.Unsubscribe("nonexistent", SubjectJobs)
}

// ── deregister ────────────────────────────────────────────────────────────────

func TestHub_Deregister_RemovesAllSubscriptions(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	for _, s := range []string{SubjectJobs, SubjectWorkers} {
		if err := h.Subscribe("c1", s, 0); err != nil {
			t.Fatalf("subscribe %q: %v", s, err)
		}
	}

	h.Deregister("c1")

	// Subsequent notify calls must not panic or block — the client is gone.
	h.NotifyJob(JobEvent{JobID: "j", Status: "running"})
	h.NotifyWorker(WorkerEvent{WorkerID: "w", Status: "online"})
}

// ── ring-buffer replay ────────────────────────────────────────────────────────

func TestHub_RingBuffer_ReplaySinceSeq(t *testing.T) {
	h := newTestHub()

	// Register a throw-away subscriber to drive ring population.
	trashCh := h.Register("trash", Scope{All: true})
	if err := h.Subscribe("trash", SubjectJobs, 0); err != nil {
		t.Fatalf("trash subscribe: %v", err)
	}

	// Push 3 events; the first one's Seq is the resume cursor.
	for i := range 3 {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "pending"})
	}
	first, ok := drainOrTimeout(trashCh, 200*time.Millisecond)
	if !ok {
		t.Fatal("trash subscriber received nothing")
	}
	drainAll(trashCh)

	// New client connects and requests replay since the first push (should
	// receive the second and third).
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, first.Seq); err != nil {
		t.Fatalf("subscribe c1: %v", err)
	}

	var replayed []Envelope
	for {
		select {
		case env := <-ch:
			replayed = append(replayed, env)
		case <-time.After(50 * time.Millisecond):
			goto done
		}
	}
done:
	if len(replayed) != 2 {
		t.Fatalf("expected 2 replayed envelopes (the second and third), got %d", len(replayed))
	}
	for _, env := range replayed {
		if env.Seq <= first.Seq {
			t.Errorf("replay returned envelope with Seq=%d, want > %d", env.Seq, first.Seq)
		}
	}
}

func TestHub_RingBuffer_ReplayAllWhenSinceSeqZero(t *testing.T) {
	h := newTestHub()
	trashCh := h.Register("trash", Scope{All: true})
	if err := h.Subscribe("trash", SubjectJobs, 0); err != nil {
		t.Fatalf("trash subscribe: %v", err)
	}
	for i := range 5 {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "pending"})
	}
	drainAll(trashCh)

	// SinceSeq 0 replays all buffered messages (hub seqs start at 1, so every
	// buffered entry satisfies seq > 0).
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe c1: %v", err)
	}

	var replayed []Envelope
	for {
		select {
		case env := <-ch:
			replayed = append(replayed, env)
		case <-time.After(50 * time.Millisecond):
			goto done
		}
	}
done:
	if len(replayed) != 5 {
		t.Fatalf("expected 5 replayed envelopes when sinceSeq=0, got %d", len(replayed))
	}
}

// ── sequence numbers ──────────────────────────────────────────────────────────

func TestHub_PushSeqIsMonotonicallyIncreasing(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	const n = 10
	for i := range n {
		h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", i), Status: "running"})
	}

	prev := uint64(0)
	for range n {
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatalf("timed out waiting for push %d", prev+1)
		}
		if env.Seq <= prev {
			t.Fatalf("non-monotonic Seq: got %d after %d", env.Seq, prev)
		}
		prev = env.Seq
	}
}

// ── concurrent safety ─────────────────────────────────────────────────────────

func TestHub_ConcurrentFanout_NoRace(t *testing.T) {
	// Run with -race to detect data races. The test itself only checks that no
	// panic or deadlock occurs; correctness of delivery count is not asserted
	// because backpressure drops are expected under load.
	h := newTestHub()
	const nClients = 8
	channels := make([]chan Envelope, nClients)
	for i := range nClients {
		id := fmt.Sprintf("c%d", i)
		channels[i] = h.Register(id, Scope{All: true})
		if err := h.Subscribe(id, SubjectJobs, 0); err != nil {
			t.Fatalf("subscribe %s: %v", id, err)
		}
	}

	var wg sync.WaitGroup
	const nEvents = 100
	wg.Add(nEvents)
	for i := range nEvents {
		go func(n int) {
			defer wg.Done()
			h.NotifyJob(JobEvent{JobID: fmt.Sprintf("j%d", n), Status: "running"})
		}(i)
	}
	wg.Wait()

	for _, ch := range channels {
		drainAll(ch)
	}
}

// ── subjectRing unit tests ────────────────────────────────────────────────────

func TestSubjectRing_Since_EmptyRing(t *testing.T) {
	r := newSubjectRing(0)
	if got := r.since(0); got != nil {
		t.Fatalf("empty ring since(0): expected nil, got %v", got)
	}
	if got := r.since(5); got != nil {
		t.Fatalf("empty ring since(5): expected nil, got %v", got)
	}
}

func TestSubjectRing_Since_SinceSeqZeroReturnsAll(t *testing.T) {
	r := newSubjectRing(0)
	for range 5 {
		r.add(Envelope{Type: TypePush, Subject: SubjectJobs}, time.Time{})
	}
	// since(0) should return all 5 entries: hub assigns seq 1-5, all > 0.
	got := r.since(0)
	if len(got) != 5 {
		t.Fatalf("since(0) must return all 5 buffered envelopes, got %d", len(got))
	}
	for _, env := range got {
		if env.Seq == 0 {
			t.Errorf("since(0) returned envelope with Seq=0, which should never be assigned")
		}
	}
}

func TestSubjectRing_Since_ReturnsCorrectSlice(t *testing.T) {
	r := newSubjectRing(0)
	for range 5 {
		r.add(Envelope{Type: TypePush, Subject: SubjectJobs}, time.Time{})
	}
	// Seq values are 1–5 (assigned by add).
	got := r.since(3)
	if len(got) != 2 {
		t.Fatalf("since(3): expected 2 envelopes (Seq 4,5), got %d", len(got))
	}
	for _, env := range got {
		if env.Seq <= 3 {
			t.Errorf("since(3) returned envelope with Seq=%d", env.Seq)
		}
	}
}

func TestSubjectRing_Add_AssignsIncreasingSeq(t *testing.T) {
	r := newSubjectRing(0)
	prev := uint64(0)
	for i := range 5 {
		seq := r.add(Envelope{Type: TypePush}, time.Time{})
		if seq == 0 {
			t.Fatalf("add[%d]: assigned seq 0, which is reserved for ping/pong", i)
		}
		if seq <= prev {
			t.Fatalf("add[%d]: seq %d is not strictly greater than previous %d", i, seq, prev)
		}
		prev = seq
	}
}

func TestHub_NotifyDiag_FansToDiagnosticsSubscribers(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler), HubOptions{})
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectDiagnostics, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.NotifyDiag(DiagEvent{
		Component: "worker:w1",
		Level:     "ERROR",
		Msg:       "boom",
		Attrs:     map[string]string{"task_id": "t1"},
		At:        time.Now().UTC(),
	})

	select {
	case env := <-ch:
		if env.Type != TypePush || env.Subject != SubjectDiagnostics {
			t.Fatalf("envelope = %+v", env)
		}
	case <-time.After(time.Second):
		t.Fatal("no diagnostics push received")
	}
}

func TestHub_DiagnosticsIsValidSubject(t *testing.T) {
	h := NewHub(slog.New(slog.DiscardHandler), HubOptions{})
	h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectDiagnostics, 0); err != nil {
		t.Fatalf("diagnostics should be a valid subject: %v", err)
	}
}

// TestHub_Subscribe_NoDuplicateAcrossRegisterAndReplay pins the exactly-once
// delivery boundary between live fan-out and ring replay.
//
// internal/api's handleSubscribe calls Subscribe twice: once with a no-replay
// cursor to register the subscription, then, after the ack has been written
// so clients always see the ack before any replayed push, again with the
// client's real since_seq to drain the ring. That split leaves a window in
// which the client is already in h.subs (so fan-out delivers to it live) while
// the replay has not yet run. An event published inside that window is both
// delivered live and appended to the ring, and without the replay ceiling the
// replay would send it a second time. A client that omits the subscribe
// payload gets since_seq==0, which replays the entire ring, so it meets this
// window on every subscribe.
func TestHub_Subscribe_NoDuplicateAcrossRegisterAndReplay(t *testing.T) {
	h := newTestHub()
	const id = "client-1"
	ch := h.Register(id, Scope{All: true})

	// Mirror handleSubscribe exactly: register with no replay...
	const noReplaySeq = ^uint64(0)
	if err := h.Subscribe(id, SubjectJobs, noReplaySeq); err != nil {
		t.Fatalf("Subscribe (register): %v", err)
	}

	// ...an event lands in the window where the ack would be written...
	h.NotifyJob(JobEvent{JobID: "job-1", Status: "running"})

	// ...then the replay pass runs with the default since_seq of 0.
	if err := h.Subscribe(id, SubjectJobs, 0); err != nil {
		t.Fatalf("Subscribe (replay): %v", err)
	}

	var got []Envelope
	for {
		select {
		case env := <-ch:
			got = append(got, env)
			continue
		default:
		}
		break
	}

	if len(got) != 1 {
		seqs := make([]uint64, len(got))
		for i, e := range got {
			seqs[i] = e.Seq
		}
		t.Fatalf("one NotifyJob delivered %d envelopes (seqs %v), want exactly 1: "+
			"an event published during subscribe was sent live and then replayed", len(got), seqs)
	}
}

// TestHub_Subscribe_ReplaysEventsPredatingSubscription is the other half of the
// boundary: suppressing the duplicate above must not suppress replay of
// events that were already buffered when the client subscribed.
//
// A first client has to be subscribed for the event to reach the ring at all
// (NotifyJob short-circuits when the subject has no subscribers and owner
// scoping is off), so the late joiner is what exercises replay.
func TestHub_Subscribe_ReplaysEventsPredatingSubscription(t *testing.T) {
	h := newTestHub()
	const noReplaySeq = ^uint64(0)

	// An early subscriber, so the event is buffered.
	h.Register("early", Scope{All: true})
	if err := h.Subscribe("early", SubjectJobs, noReplaySeq); err != nil {
		t.Fatalf("Subscribe (early): %v", err)
	}
	h.NotifyJob(JobEvent{JobID: "job-old", Status: "running"})

	// A late joiner must receive it via replay.
	late := h.Register("late", Scope{All: true})
	if err := h.Subscribe("late", SubjectJobs, noReplaySeq); err != nil {
		t.Fatalf("Subscribe (late, register): %v", err)
	}
	if err := h.Subscribe("late", SubjectJobs, 0); err != nil {
		t.Fatalf("Subscribe (late, replay): %v", err)
	}

	select {
	case env := <-late:
		var push JobSummaryPush
		if err := json.Unmarshal(env.Payload, &push); err != nil {
			t.Fatalf("unmarshal replayed push: %v", err)
		}
		if push.JobID != "job-old" {
			t.Fatalf("replayed job_id = %q, want job-old", push.JobID)
		}
	default:
		t.Fatal("event buffered before the late client subscribed was not replayed")
	}
}

func TestNotifyTask_CarriesProgress(t *testing.T) {
	const jobID = "job-abc"
	taskSubject := fmt.Sprintf(SubjectJobTasksFmt, jobID)
	pct := 42

	h := newTestHub()
	jobsCh := h.Register("c-jobs", Scope{All: true})
	taskCh := h.Register("c-tasks", Scope{All: true})
	for _, sub := range []struct{ id, subject string }{{"c-jobs", SubjectJobs}, {"c-tasks", taskSubject}} {
		if err := h.Subscribe(sub.id, sub.subject, 0); err != nil {
			t.Fatal(err)
		}
	}
	h.NotifyTask(TaskEvent{JobID: jobID, TaskID: "t1", Status: "running", Progress: &pct, StatusText: "frame 3"})
	for name, ch := range map[string]<-chan Envelope{"jobs": jobsCh, "tasks": taskCh} {
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatalf("%s subscriber got nothing", name)
		}
		if !strings.Contains(string(env.Payload), `"progress":42,"status_text":"frame 3"`) {
			t.Errorf("%s payload = %s, want progress and status_text", name, env.Payload)
		}
	}

	h.NotifyTask(TaskEvent{JobID: jobID, TaskID: "t1", Status: "running"})
	for name, ch := range map[string]<-chan Envelope{"jobs": jobsCh, "tasks": taskCh} {
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatalf("%s subscriber got nothing", name)
		}
		if strings.Contains(string(env.Payload), "progress") || strings.Contains(string(env.Payload), "status_text") {
			t.Errorf("%s payload = %s, want neither key", name, env.Payload)
		}
	}
}

// ── per-subject sequence numbers ──────────────────────────────────────────────

// seedTime is a fixed wall-clock time for hubs built with a fake clock:
// 1.8e15 microseconds since the epoch.
var seedTime = time.UnixMicro(1_800_000_000_000_000)

func TestHub_SeqSeededFromClock(t *testing.T) {
	h := newClockedHub(&fakeClock{t: seedTime})
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("no push received")
	}
	if want := uint64(1_800_000_000_000_001); env.Seq != want {
		t.Fatalf("first push Seq = %d, want %d (clock seed in microseconds + 1)", env.Seq, want)
	}
}

func TestHub_SeqExceedsPreviousHubAfterRestart(t *testing.T) {
	const subject = "tasks/t1/logs"
	before := newClockedHub(&fakeClock{t: seedTime})
	for i := range 100 {
		before.NotifyLog(LogEvent{TaskID: "t1", SeqNum: int64(i + 1), Stream: "stdout", Data: "x"})
	}
	old := ringSeqs(before, subject)
	if len(old) != 100 {
		t.Fatalf("first hub buffered %d pushes, want 100", len(old))
	}

	after := newClockedHub(&fakeClock{t: seedTime.Add(time.Millisecond)})
	after.NotifyLog(LogEvent{TaskID: "t1", SeqNum: 1, Stream: "stdout", Data: "y"})
	got := ringSeqs(after, subject)
	if len(got) != 1 {
		t.Fatalf("restarted hub buffered %d pushes, want 1", len(got))
	}
	if got[0] <= old[len(old)-1] {
		t.Fatalf("restarted hub's first Seq %d does not exceed the previous hub's last %d: "+
			"a client resuming with its old cursor would skip it", got[0], old[len(old)-1])
	}
}

func TestHub_SeqsConsecutivePerSubject(t *testing.T) {
	h := newClockedHub(&fakeClock{t: seedTime})
	h.NotifyLog(logEvent("a", 1))
	h.NotifyLog(logEvent("b", 1))
	h.NotifyLog(logEvent("a", 2))
	h.NotifyLog(logEvent("b", 2))
	h.NotifyLog(logEvent("a", 3))

	a := replaySeqs(t, h, "c1", "tasks/a/logs")
	if len(a) != 3 {
		t.Fatalf("got %d buffered pushes on a, want 3", len(a))
	}
	for i := 1; i < len(a); i++ {
		if a[i] != a[i-1]+1 {
			t.Fatalf("subject a got Seqs %v, want consecutive values: pushes on b must not consume them", a)
		}
	}
}

// TestHub_RingSeqSeededWhenRingCreated pins the HA case: a standby builds its
// hub when it warms up, long before it is promoted, and its subjects' seqs
// must still start above whatever the old leader sent up to the promotion.
func TestHub_RingSeqSeededWhenRingCreated(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	clk.advance(time.Hour)
	h.NotifyLog(logEvent("a", 1))

	got := ringSeqs(h, "tasks/a/logs")
	want := uint64(seedTime.Add(time.Hour).UnixMicro()) + 1
	if len(got) != 1 || got[0] != want {
		t.Fatalf("first push on a ring created an hour after the hub got Seqs %v, want [%d]", got, want)
	}
}

func TestHub_RecreatedRingSeqsExceedEvictedRing_ClockBehind(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	for i := range 10 {
		h.NotifyLog(logEvent("a", int64(i+1)))
	}
	old := ringSeqs(h, "tasks/a/logs")
	clk.advance(ringIdleTTL + time.Second)
	if n := h.sweepRings(clk.now()); n != 1 {
		t.Fatalf("sweep evicted %d rings, want 1", n)
	}

	clk.mu.Lock()
	clk.t = seedTime.Add(-time.Hour) // the clock stepped back
	clk.mu.Unlock()
	h.NotifyLog(logEvent("a", 11))

	got := ringSeqs(h, "tasks/a/logs")
	if len(got) != 1 || got[0] <= old[len(old)-1] {
		t.Fatalf("recreated ring got Seqs %v, want one above the evicted ring's last %d", got, old[len(old)-1])
	}
}

func TestHub_JoinReportsReplayGap(t *testing.T) {
	const subject = "tasks/t/logs"
	push := func(h *Hub, n int) []uint64 {
		for i := range n {
			h.NotifyLog(logEvent("t", int64(i+1)))
		}
		return ringSeqs(h, subject)
	}
	earlier := newClockedHub(&fakeClock{t: seedTime.Add(-time.Hour)})
	beforeRestart := push(earlier, 3)

	tests := []struct {
		name   string
		pushes int
		cursor func(seqs []uint64) uint64
		want   bool
	}{
		{"zero replays the whole buffer", 3, func([]uint64) uint64 { return 0 }, false},
		{"no-replay cursor", 3, func([]uint64) uint64 { return ^uint64(0) }, false},
		{"cursor at the head", 3, func(s []uint64) uint64 { return s[len(s)-1] }, false},
		{"cursor inside the buffer", 3, func(s []uint64) uint64 { return s[0] }, false},
		{"cursor just before the oldest buffered", 3, func(s []uint64) uint64 { return s[0] - 1 }, false},
		{"cursor fell out of the buffer", ringBufSize + 10, func(s []uint64) uint64 { return s[0] - 2 }, true},
		{"cursor ahead of the head", 3, func(s []uint64) uint64 { return s[len(s)-1] + 1 }, true},
		{"cursor from before a restart", 3, func([]uint64) uint64 { return beforeRestart[2] }, true},
		{"cursor on a subject with no pushes", 0, func([]uint64) uint64 { return 5 }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newClockedHub(&fakeClock{t: seedTime})
			seqs := push(h, tc.pushes)
			ch := h.Register("c1", Scope{All: true})

			j, err := h.Join("c1", subject, tc.cursor(seqs))
			if err != nil {
				t.Fatalf("join: %v", err)
			}
			if j.ReplayGap != tc.want {
				t.Errorf("replay gap = %v, want %v", j.ReplayGap, tc.want)
			}
			if len(ch) != 0 {
				t.Errorf("join queued %d envelopes, want none: it must not replay", len(ch))
			}
		})
	}
}

func TestHub_Join_ErrorsLikeSubscribe(t *testing.T) {
	h := newTestHub()
	if _, err := h.Join("nobody", SubjectJobs, 0); err == nil {
		t.Error("join by an unregistered client succeeded")
	}
	h.Register("c1", Scope{All: true})
	if _, err := h.Join("c1", "not/a/subject", 0); err == nil {
		t.Error("join to an invalid subject succeeded")
	}
}

// TestHub_JoinReportsGapForPushesSkippedWithoutSubscribers covers the subjects
// whose pushes are dropped, not buffered, while nobody is subscribed: a client
// resuming from a cursor taken before such a push must be told of the gap.
func TestHub_JoinReportsGapForPushesSkippedWithoutSubscribers(t *testing.T) {
	subjects := []struct {
		subject string
		notify  func(h *Hub)
	}{
		{SubjectWorkers, func(h *Hub) { h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"}) }},
		{SubjectDiagnostics, func(h *Hub) { h.NotifyDiag(DiagEvent{Component: "server", Level: "INFO", Msg: "m"}) }},
		{"jobs/j1/tasks", func(h *Hub) { h.NotifyTask(TaskEvent{JobID: "j1", TaskID: "t1", Status: "running"}) }},
		{SubjectJobs, func(h *Hub) { h.NotifyJob(JobEvent{JobID: "j1", Status: "running"}) }},
		{SubjectLabels, func(h *Hub) { h.NotifyLabels() }},
	}
	for _, s := range subjects {
		for _, skipped := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/skipped=%v", s.subject, skipped), func(t *testing.T) {
				h := newClockedHub(&fakeClock{t: seedTime})
				ch := h.Register("c1", Scope{All: true})
				if err := h.Subscribe("c1", s.subject, 0); err != nil {
					t.Fatalf("subscribe: %v", err)
				}
				s.notify(h)
				seen, ok := drainOrTimeout(ch, 200*time.Millisecond)
				if !ok {
					t.Fatal("no live push")
				}
				h.Deregister("c1")
				if skipped {
					s.notify(h)
				}

				h.Register("c2", Scope{All: true})
				j, err := h.Join("c2", s.subject, seen.Seq)
				if err != nil {
					t.Fatalf("join: %v", err)
				}
				if j.ReplayGap != skipped {
					t.Errorf("replay gap = %v, want %v", j.ReplayGap, skipped)
				}
			})
		}
	}
}

// TestHub_JoinNoGapForCursorAfterSkippedPushes pins that the gap reported for
// skipped pushes covers only cursors from before them: a client that saw a
// push made after subscribers returned has missed nothing.
func TestHub_JoinNoGapForCursorAfterSkippedPushes(t *testing.T) {
	h := newClockedHub(&fakeClock{t: seedTime})
	h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})
	h.Unsubscribe("c1", SubjectWorkers)
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "offline"}) // skipped

	ch := h.Register("c2", Scope{All: true})
	if err := h.Subscribe("c2", SubjectWorkers, noReplaySeq); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})
	seen, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("no live push")
	}

	h.Register("c3", Scope{All: true})
	j, err := h.Join("c3", SubjectWorkers, seen.Seq)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if j.ReplayGap {
		t.Error("replay gap reported for a cursor taken after the skipped push")
	}
}

// TestHub_ReplayHoldsWhatJoinReported pins that the replay is the one Join
// judged complete: pushes that arrive between Join and Replay (while the ack
// is being written) must not overwrite it.
func TestHub_ReplayHoldsWhatJoinReported(t *testing.T) {
	const subject = "tasks/t/logs"
	h := newClockedHub(&fakeClock{t: seedTime})
	for i := range 10 {
		h.NotifyLog(logEvent("t", int64(i+1)))
	}
	seqs := ringSeqs(h, subject)
	ch := h.Register("c1", Scope{All: true})

	j, err := h.Join("c1", subject, seqs[2])
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if j.ReplayGap {
		t.Fatal("precondition: a cursor inside the buffer reported a gap")
	}
	for i := range ringBufSize {
		h.NotifyLog(logEvent("t", int64(11+i)))
	}
	drainAll(ch) // the live pushes

	h.Replay(j)
	var got []uint64
	for len(ch) > 0 {
		got = append(got, (<-ch).Seq)
	}
	if want := seqs[3:]; !slices.Equal(got, want) {
		t.Fatalf("replayed Seqs %v, want %v: Join reported no gap, so the replay must hold every push after the cursor", got, want)
	}
}

func TestHub_ConcurrentPushesOneSubject_ReplayInSeqOrder(t *testing.T) {
	const (
		goroutines = 8
		perG       = 30 // 240 in all, under ringBufSize so nothing is overwritten
	)
	h := newClockedHub(&fakeClock{t: seedTime})
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range perG {
				h.NotifyLog(LogEvent{TaskID: "t1", SeqNum: int64(g*perG + i + 1), Stream: "stdout", Data: "x"})
			}
		})
	}
	wg.Wait()

	seqs := ringSeqs(h, "tasks/t1/logs")
	if len(seqs) != goroutines*perG {
		t.Fatalf("replayed %d pushes, want %d", len(seqs), goroutines*perG)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("replay out of seq order at %d: %d after %d", i, seqs[i], seqs[i-1])
		}
	}
}

// ── idle ring eviction ────────────────────────────────────────────────────────

// hasRing reports whether subject currently has a ring.
func hasRing(h *Hub, subject string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.rings[subject]
	return ok
}

func logEvent(taskID string, n int64) LogEvent {
	return LogEvent{TaskID: taskID, SeqNum: n, Stream: "stdout", Data: "x"}
}

func TestHub_SweepEvictsIdleUnsubscribedRing(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	h.NotifyLog(logEvent("a", 1))

	clk.advance(ringIdleTTL + time.Second)
	h.NotifyLog(logEvent("b", 1)) // the push that runs the sweep

	if hasRing(h, "tasks/a/logs") {
		t.Fatal("ring idle past ringIdleTTL with no subscribers was not evicted")
	}
	if !hasRing(h, "tasks/b/logs") {
		t.Fatal("ring just written was evicted")
	}
}

func TestHub_SweepKeepsSubscribedRing(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", "tasks/a/logs", 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.NotifyLog(logEvent("a", 1))

	clk.advance(time.Hour)
	h.NotifyLog(logEvent("b", 1))

	if !hasRing(h, "tasks/a/logs") {
		t.Fatal("ring with a subscriber was evicted")
	}
}

func TestHub_SweepKeepsRecentRing(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	clk.advance(ringSweepEvery) // the first sweep is due
	h.NotifyLog(logEvent("a", 1))

	clk.advance(ringIdleTTL - time.Second)
	h.NotifyLog(logEvent("b", 1))

	if !hasRing(h, "tasks/a/logs") {
		t.Fatal("ring written less than ringIdleTTL ago was evicted")
	}
	if got := replaySeqs(t, h, "c1", "tasks/a/logs"); len(got) != 1 {
		t.Fatalf("late subscriber replayed %d chunks, want the 1 buffered", len(got))
	}
}

func TestHub_SweepThrottled(t *testing.T) {
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	h.NotifyLog(logEvent("a", 1))

	clk.advance(ringIdleTTL + time.Second)
	h.lastSweep.Store(clk.now().Add(-30 * time.Second).UnixNano())
	h.NotifyLog(logEvent("b", 1))
	if !hasRing(h, "tasks/a/logs") {
		t.Fatal("sweep ran less than ringSweepEvery after the previous one")
	}

	clk.advance(31 * time.Second)
	h.NotifyLog(logEvent("b", 2))
	if hasRing(h, "tasks/a/logs") {
		t.Fatal("sweep due after ringSweepEvery did not evict the idle ring")
	}
}

func TestHub_ResumeAfterEviction_ReplaysNewEvents(t *testing.T) {
	const subject = "tasks/a/logs"
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", subject, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	h.NotifyLog(logEvent("a", 1))
	seen, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("no live push")
	}
	h.Unsubscribe("c1", subject)

	clk.advance(ringIdleTTL + time.Second)
	h.NotifyLog(logEvent("b", 1)) // evicts a's ring
	if hasRing(h, subject) {
		t.Fatal("precondition: a's ring should have been evicted")
	}
	h.NotifyLog(logEvent("a", 2)) // a new ring for a

	if err := h.Subscribe("c1", subject, seen.Seq); err != nil {
		t.Fatalf("resubscribe: %v", err)
	}
	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatalf("resuming with since_seq %d after an eviction replayed nothing", seen.Seq)
	}
	if env.Seq <= seen.Seq {
		t.Fatalf("replayed Seq %d does not exceed the cursor %d", env.Seq, seen.Seq)
	}
}

func TestHub_SweepRacingFanout_NoOrphanedEvent(t *testing.T) {
	const subject = "tasks/a/logs"
	clk := &fakeClock{t: seedTime}
	h := newClockedHub(clk)
	h.NotifyLog(logEvent("a", 1))
	clk.advance(ringIdleTTL + time.Second) // a's ring is now evictable

	done := make(chan int, 1)
	h.testAfterRingLookup = func() {
		h.testAfterRingLookup = nil
		go func() { done <- h.sweepRings(clk.now()) }()
		select {
		case <-done:
			done <- 0 // put it back for the read below
		case <-time.After(50 * time.Millisecond):
		}
	}
	h.NotifyLog(logEvent("a", 2))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fanout never ran testAfterRingLookup, or the sweep never finished")
	}

	if !hasRing(h, subject) {
		t.Fatal("a sweep racing a push deleted the ring the push wrote to: the event is lost to replay")
	}
	if got := replaySeqs(t, h, "c1", subject); len(got) != 2 {
		t.Fatalf("replayed %d chunks, want 2", len(got))
	}
}

func TestHub_ConcurrentSubscribeAndPush_ExactlyOnce(t *testing.T) {
	h := newTestHub()
	for round := range 500 {
		taskID := fmt.Sprintf("t%d", round)
		subject := fmt.Sprintf(SubjectTaskLogsFmt, taskID)
		id := fmt.Sprintf("c%d", round)
		ch := h.Register(id, Scope{All: true})

		var wg sync.WaitGroup
		wg.Go(func() {
			h.NotifyLog(logEvent(taskID, 1))
		})
		wg.Go(func() {
			// The handleSubscribe pattern: join, then replay after the ack.
			j, err := h.Join(id, subject, 0)
			if err != nil {
				t.Errorf("join: %v", err)
				return
			}
			h.Replay(j)
		})
		wg.Wait()

		n := 0
		for {
			select {
			case <-ch:
				n++
				continue
			default:
			}
			break
		}
		if n != 1 {
			t.Fatalf("round %d: one push reached a subscribing client %d times, want exactly 1", round, n)
		}
		h.Deregister(id)
	}
}

// ── disconnect racing a send ──────────────────────────────────────────────────

// noPanic runs f and fails the test if it panics, naming what panicked.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s panicked: %v", what, r)
		}
	}()
	f()
}

func TestHub_DeregisterRacingFanout_NoPanic(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, noReplaySeq); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Disconnect after fanout has taken its subscriber snapshot and released
	// h.mu, and before it sends to the snapshot.
	ran := false
	h.testBeforeSend = func() {
		h.testBeforeSend = nil
		ran = true
		h.Deregister("c1")
	}
	noPanic(t, "a push racing Deregister", func() {
		h.NotifyWorker(WorkerEvent{WorkerID: "w", Status: "online"})
	})
	if !ran {
		t.Fatal("fanout never ran testBeforeSend")
	}
	if _, ok := <-ch; ok {
		t.Fatal("a push reached a client after Deregister")
	}
}

func TestHub_ReplayAfterDeregister_NoPanic(t *testing.T) {
	h := newTestHub()
	h.NotifyLog(logEvent("a", 1)) // log subjects always buffer: something to replay
	ch := h.Register("c1", Scope{All: true})
	j, err := h.Join("c1", fmt.Sprintf(SubjectTaskLogsFmt, "a"), 0)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if len(j.replay) == 0 {
		t.Fatal("join owes no replay; the test needs one")
	}

	h.Deregister("c1")
	noPanic(t, "Replay after Deregister", func() { h.Replay(j) })
	if _, ok := <-ch; ok {
		t.Fatal("a replayed push reached a client after Deregister")
	}
}

// TestHub_ConcurrentDeregisterAndPush_NoPanic depends on the race detector:
// without -race it rarely hits the interleaving that panics.
// TestHub_DeregisterRacingFanout_NoPanic forces that interleaving.
func TestHub_ConcurrentDeregisterAndPush_NoPanic(t *testing.T) {
	h := newTestHub()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		// t.Fatalf may not be called off the test goroutine, so a panic here
		// is reported with t.Errorf rather than through noPanic.
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a push racing Deregister panicked: %v", r)
			}
		}()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			h.NotifyWorker(WorkerEvent{WorkerID: fmt.Sprintf("w%d", i), Status: "online"})
		}
	})
	for round := range 2000 {
		id := fmt.Sprintf("c%d", round)
		h.Register(id, Scope{All: true})
		if err := h.Subscribe(id, SubjectWorkers, noReplaySeq); err != nil {
			t.Fatalf("subscribe: %v", err)
		}
		h.Deregister(id)
	}
	close(stop)
	wg.Wait()
}

// ── jobs/{id} subject ─────────────────────────────────────────────────────────

func TestIsValidSubject_JobSubject(t *testing.T) {
	tests := []struct {
		subject string
		want    bool
	}{
		{"jobs/abc", true},
		{"jobs/", false},
		{"jobs/a/b", false},
		{"jobs/a/tasks", true},
		{"jobs", true},
		{"labels", true},
		{"labels/x", false},
	}
	for _, tt := range tests {
		t.Run(tt.subject, func(t *testing.T) {
			if got := isValidSubject(tt.subject); got != tt.want {
				t.Errorf("isValidSubject(%q) = %v, want %v", tt.subject, got, tt.want)
			}
		})
	}
}

func TestNotifyJob_FansOutToJobSubject(t *testing.T) {
	h := newTestHub()
	chA := h.Register("a", Scope{All: true})
	chB := h.Register("b", Scope{All: true})
	if err := h.Subscribe("a", "jobs/j1", 0); err != nil {
		t.Fatal(err)
	}
	if err := h.Subscribe("b", "jobs/j2", 0); err != nil {
		t.Fatal(err)
	}

	h.NotifyJob(JobEvent{JobID: "j1", Status: "completed"})

	env, ok := drainOrTimeout(chA, 200*time.Millisecond)
	if !ok {
		t.Fatal("subscriber of jobs/j1 got nothing")
	}
	if env.Subject != "jobs/j1" {
		t.Errorf("subject = %q, want jobs/j1", env.Subject)
	}
	var push JobSummaryPush
	if err := json.Unmarshal(env.Payload, &push); err != nil {
		t.Fatal(err)
	}
	if push.Status != "completed" || push.JobID != "j1" {
		t.Errorf("payload = %+v, want job j1 completed", push)
	}
	if _, ok := drainOrTimeout(chA, 50*time.Millisecond); ok {
		t.Error("subscriber of jobs/j1 got a second push")
	}
	if _, ok := drainOrTimeout(chB, 50*time.Millisecond); ok {
		t.Error("subscriber of jobs/j2 got a push for j1")
	}
}

func TestNotifyJob_UnwatchedJobSubjectNoRing(t *testing.T) {
	h := newTestHub()
	h.NotifyJob(JobEvent{JobID: "j1", Status: "completed"})
	if hasRing(h, "jobs/j1") {
		t.Error("ring created for an unwatched jobs/j1")
	}
}

func TestNotifyJob_JobsSubjectUnchanged(t *testing.T) {
	h := newTestHub()
	ch := h.Register("a", Scope{All: true})
	if err := h.Subscribe("a", SubjectJobs, 0); err != nil {
		t.Fatal(err)
	}
	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})
	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("jobs subscriber got nothing")
	}
	if env.Subject != SubjectJobs || !strings.Contains(string(env.Payload), `"status":"running"`) {
		t.Errorf("got %q %s", env.Subject, env.Payload)
	}
	if hasRing(h, "jobs/j1") {
		t.Error("ring created for an unwatched jobs/j1")
	}
}

// ── overflow marks ────────────────────────────────────────────────────────────

// fillSendBuf subscribes clientID to subject without replay and pushes
// exactly enough events on it to fill the client's send buffer.
func fillSendBuf(t *testing.T, h *Hub, clientID, jobID string) string {
	t.Helper()
	subject := fmt.Sprintf(SubjectJobFmt, jobID)
	if err := h.Subscribe(clientID, subject, noReplaySeq); err != nil {
		t.Fatalf("subscribe %s: %v", subject, err)
	}
	for range clientSendBuf {
		h.NotifyJob(JobEvent{JobID: jobID, Status: "running"})
	}
	return subject
}

func signaled(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestOverflow_MarkedOnDrop(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	sig := h.OverflowSignal("c1")
	if sig == nil {
		t.Fatal("OverflowSignal returned nil for a registered client")
	}
	subject := fillSendBuf(t, h, "c1", "j1")
	if err := h.Subscribe("c1", SubjectWorkers, noReplaySeq); err != nil {
		t.Fatal(err)
	}

	if got := h.TakeOverflow("c1"); len(got) != 0 {
		t.Fatalf("TakeOverflow before any drop = %v, want none", got)
	}
	if signaled(sig) {
		t.Fatal("overflow signaled before any drop")
	}

	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})
	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})
	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})

	if !signaled(sig) {
		t.Fatal("no overflow signal after a drop")
	}
	if got, want := h.TakeOverflow("c1"), []string{subject, SubjectWorkers}; !slices.Equal(got, want) {
		t.Fatalf("TakeOverflow = %v, want %v", got, want)
	}
	if got := h.TakeOverflow("c1"); len(got) != 0 {
		t.Fatalf("second TakeOverflow = %v, want none", got)
	}
}

func TestOverflow_MarkedOnReplayDrop(t *testing.T) {
	h := newTestHub()
	h.Register("primer", Scope{All: true})
	if err := h.Subscribe("primer", SubjectWorkers, noReplaySeq); err != nil {
		t.Fatal(err)
	}
	for i := range clientSendBuf + 10 {
		h.NotifyWorker(WorkerEvent{WorkerID: fmt.Sprintf("w%d", i), Status: "online"})
	}

	h.Register("late", Scope{All: true})
	if err := h.Subscribe("late", SubjectWorkers, 0); err != nil {
		t.Fatal(err)
	}
	if !signaled(h.OverflowSignal("late")) {
		t.Fatal("no overflow signal after a replay drop")
	}
	if got := h.TakeOverflow("late"); !slices.Equal(got, []string{SubjectWorkers}) {
		t.Fatalf("TakeOverflow = %v, want [%s]", got, SubjectWorkers)
	}
}

func TestOverflow_ClearedOnUnsubscribe(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	subject := fillSendBuf(t, h, "c1", "j1")
	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})

	h.Unsubscribe("c1", subject)

	if got := h.TakeOverflow("c1"); len(got) != 0 {
		t.Fatalf("TakeOverflow after unsubscribe = %v, want none", got)
	}
}

func TestOverflow_UnknownClient(t *testing.T) {
	h := newTestHub()
	if got := h.TakeOverflow("nope"); got != nil {
		t.Errorf("TakeOverflow(unknown) = %v, want nil", got)
	}
	if got := h.OverflowSignal("nope"); got != nil {
		t.Error("OverflowSignal(unknown) is not nil")
	}

	h.Register("c1", Scope{All: true})
	fillSendBuf(t, h, "c1", "j1")
	h.NotifyJob(JobEvent{JobID: "j1", Status: "running"})
	h.Deregister("c1")
	if got := h.TakeOverflow("c1"); got != nil {
		t.Errorf("TakeOverflow after deregister = %v, want nil", got)
	}
}

// ── task push kind ────────────────────────────────────────────────────────────

func TestTaskPush_Kind(t *testing.T) {
	const jobID = "job-kind"
	taskSubject := fmt.Sprintf(SubjectJobTasksFmt, jobID)
	pct := 10

	tests := []struct {
		name string
		ev   TaskEvent
		want string
	}{
		{"unset is status", TaskEvent{JobID: jobID, TaskID: "t1", Status: "running"}, TaskKindStatus},
		{"status", TaskEvent{JobID: jobID, TaskID: "t1", Status: "succeeded", Kind: TaskKindStatus}, TaskKindStatus},
		{"progress", TaskEvent{JobID: jobID, TaskID: "t1", Status: "running", Progress: &pct, Kind: TaskKindProgress}, TaskKindProgress},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHub()
			jobsCh := h.Register("c-jobs", Scope{All: true})
			taskCh := h.Register("c-tasks", Scope{All: true})
			if err := h.Subscribe("c-jobs", SubjectJobs, 0); err != nil {
				t.Fatal(err)
			}
			if err := h.Subscribe("c-tasks", taskSubject, 0); err != nil {
				t.Fatal(err)
			}
			h.NotifyTask(tc.ev)
			for name, ch := range map[string]<-chan Envelope{"jobs": jobsCh, "tasks": taskCh} {
				env, ok := drainOrTimeout(ch, 200*time.Millisecond)
				if !ok {
					t.Fatalf("%s subscriber got nothing", name)
				}
				var p struct {
					Kind *string `json:"kind"`
				}
				if err := json.Unmarshal(env.Payload, &p); err != nil {
					t.Fatal(err)
				}
				if p.Kind == nil || *p.Kind != tc.want {
					t.Errorf("%s payload = %s, want kind %q", name, env.Payload, tc.want)
				}
			}
		})
	}

	t.Run("job push has no kind", func(t *testing.T) {
		h := newTestHub()
		ch := h.Register("c1", Scope{All: true})
		if err := h.Subscribe("c1", SubjectJobs, 0); err != nil {
			t.Fatal(err)
		}
		h.NotifyJob(JobEvent{JobID: jobID, Status: "running"})
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatal("no push")
		}
		if strings.Contains(string(env.Payload), `"kind"`) {
			t.Errorf("job push payload = %s, want no kind", env.Payload)
		}
	})
}

// ── live subscribe cursor ─────────────────────────────────────────────────────

func TestSubscribePayload_Cursor(t *testing.T) {
	tests := []struct {
		name    string
		p       SubscribePayload
		want    uint64
		wantErr bool
	}{
		{"default replays all", SubscribePayload{}, 0, false},
		{"since_seq", SubscribePayload{SinceSeq: 7}, 7, false},
		{"live replays nothing", SubscribePayload{Live: true}, noReplaySeq, false},
		{"live with since_seq", SubscribePayload{Live: true, SinceSeq: 7}, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.p.Cursor()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && got != tc.want {
				t.Errorf("cursor = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestNotifyJobMissed_MarksSubscribers checks that a job event the server could
// not build reaches every subscriber of the job's subject and of the job list
// as an overflow, signaled at once, and that no one else is marked.
func TestNotifyJobMissed_MarksSubscribers(t *testing.T) {
	h := newTestHub()
	subscribe := func(id string, subjects ...string) <-chan struct{} {
		t.Helper()
		h.Register(id, Scope{All: true})
		for _, subject := range subjects {
			if err := h.Subscribe(id, subject, noReplaySeq); err != nil {
				t.Fatalf("subscribe %s %s: %v", id, subject, err)
			}
		}
		return h.OverflowSignal(id)
	}
	jobSubject := fmt.Sprintf(SubjectJobFmt, "j1")
	both := subscribe("both", jobSubject, SubjectJobs)
	job := subscribe("job", jobSubject)
	list := subscribe("list", SubjectJobs)
	other := subscribe("other", fmt.Sprintf(SubjectJobFmt, "j2"), SubjectWorkers)

	h.NotifyJobMissed("j1")

	for _, tc := range []struct {
		id   string
		sig  <-chan struct{}
		want []string
	}{
		{"both", both, []string{SubjectJobs, jobSubject}},
		{"job", job, []string{jobSubject}},
		{"list", list, []string{SubjectJobs}},
		{"other", other, nil},
	} {
		if got := signaled(tc.sig); got != (tc.want != nil) {
			t.Errorf("%s: signaled = %v, want %v", tc.id, got, tc.want != nil)
		}
		if got := h.TakeOverflow(tc.id); !slices.Equal(got, tc.want) {
			t.Errorf("%s: TakeOverflow = %v, want %v", tc.id, got, tc.want)
		}
	}
}

// TestNotifyJobMissed_SkipsDeregisteredClient checks that a client that has
// gone is not marked or signaled.
func TestNotifyJobMissed_SkipsDeregisteredClient(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectJobs, noReplaySeq); err != nil {
		t.Fatal(err)
	}
	h.Deregister("c1")
	h.NotifyJobMissed("j1") // must not panic or mark a closed client
	if got := h.TakeOverflow("c1"); got != nil {
		t.Errorf("TakeOverflow after deregister = %v, want nil", got)
	}
}

// TestTakeOverflow_FiltersHeld checks that subjects passed back as held are
// merged with new marks, without repeats, and dropped once the client no
// longer holds them.
func TestTakeOverflow_FiltersHeld(t *testing.T) {
	h := newTestHub()
	h.Register("c1", Scope{All: true})
	for _, subject := range []string{SubjectJobs, SubjectWorkers} {
		if err := h.Subscribe("c1", subject, noReplaySeq); err != nil {
			t.Fatal(err)
		}
	}
	h.NotifyJobMissed("j1") // marks SubjectJobs
	h.Unsubscribe("c1", SubjectWorkers)

	got := h.TakeOverflow("c1", SubjectJobs, SubjectWorkers, "jobs/never-held")
	if want := []string{SubjectJobs}; !slices.Equal(got, want) {
		t.Fatalf("TakeOverflow = %v, want %v", got, want)
	}
}

// ── worker push kind and farm alert push ──────────────────────────────────────

func TestHub_NotifyWorker_KindStatus(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.NotifyWorker(WorkerEvent{WorkerID: "w1", Status: "online"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive worker push")
	}
	if !strings.Contains(string(env.Payload), `"kind":"status"`) {
		t.Errorf("worker push payload = %s, want kind status", env.Payload)
	}
}

func TestHub_NotifyFarmAlert(t *testing.T) {
	h := newTestHub()
	ch := h.Register("c1", Scope{All: true})
	if err := h.Subscribe("c1", SubjectWorkers, 0); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	h.NotifyFarmAlert(FarmAlertEvent{FarmID: "f1", Reason: "r"})

	env, ok := drainOrTimeout(ch, 200*time.Millisecond)
	if !ok {
		t.Fatal("did not receive farm alert push")
	}
	if env.Subject != SubjectWorkers {
		t.Fatalf("subject = %q, want %q", env.Subject, SubjectWorkers)
	}
	const want = `{"kind":"farm_alert","farm_id":"f1","reason":"r"}`
	if string(env.Payload) != want {
		t.Errorf("payload = %s, want %s", env.Payload, want)
	}
}

// TestHub_NotifyLabels: a labels push is empty and reaches every labels
// subscriber, an owner-scoped one included, because it names no job.
func TestHub_NotifyLabels(t *testing.T) {
	h := newTestHub()
	all := h.Register("all", Scope{All: true})
	scoped := h.Register("bob", Scope{Owner: "bob"})
	jobs := h.Register("jobs", Scope{All: true})
	if err := h.Subscribe("jobs", SubjectJobs, 0); err != nil {
		t.Fatalf("subscribe jobs: %v", err)
	}
	for _, id := range []string{"all", "bob"} {
		if err := h.Subscribe(id, SubjectLabels, 0); err != nil {
			t.Fatalf("subscribe %s: %v", id, err)
		}
	}

	h.NotifyLabels()

	for name, ch := range map[string]chan Envelope{"all": all, "scoped": scoped} {
		env, ok := drainOrTimeout(ch, 200*time.Millisecond)
		if !ok {
			t.Fatalf("%s: did not receive labels push", name)
		}
		if env.Subject != SubjectLabels {
			t.Errorf("%s: subject = %q, want %q", name, env.Subject, SubjectLabels)
		}
		const want = `{}`
		if string(env.Payload) != want {
			t.Errorf("%s: payload = %s, want %s", name, env.Payload, want)
		}
	}
	if env, ok := drainOrTimeout(jobs, 50*time.Millisecond); ok {
		t.Errorf("jobs subscriber received %+v, want nothing", env)
	}
}

// TestHub_NotifyLabels_Unwatched: with no labels subscriber nothing is built
// or buffered.
func TestHub_NotifyLabels_Unwatched(t *testing.T) {
	h := newTestHub()
	h.NotifyLabels()
	h.mu.RLock()
	defer h.mu.RUnlock()
	if ring := h.rings[SubjectLabels]; ring != nil {
		t.Errorf("labels ring exists after an unwatched NotifyLabels")
	}
}

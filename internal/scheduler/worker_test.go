// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/storetest"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func registerMsg(t *testing.T, workerID, instance string) *fakeJSMsg {
	t.Helper()
	return registerMsgStamped(t, workerID, instance, time.Time{})
}

// registerMsgStamped is registerMsg as the broker delivered it: stamp is the
// JetStream timestamp of the message (zero for none).
func registerMsgStamped(t *testing.T, workerID, instance string, stamp time.Time) *fakeJSMsg {
	t.Helper()
	return &fakeJSMsg{
		subject: bus.WorkerRegisterSubject(workerID), stamp: stamp,
		data: workerMsgJSON(t, protocol.RegisterMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeRegister,
			WorkerID: workerID, FarmID: "farm-1", Hostname: "node-stale", InstanceID: instance,
		}),
	}
}

// TestHandleRegister_StaleRegistrationAckedNotReclaimed pins the scheduler side
// of registration ordering: a registration the broker stamped earlier than the
// recorded one (a late redelivery of an older process's message) is acked
// (never Nak'd, since redelivery cannot make it current), logged with both
// stamps, and neither rolls the instance back nor reclaims the live process's
// task, nor announces a worker event; the live process's next registration then
// still reclaims nothing.
func TestHandleRegister_StaleRegistrationAckedNotReclaimed(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, taskID, _ := seedStaleWorkerWithTask(t, st, 0)
			var logs bytes.Buffer
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.logger = slog.New(slog.NewTextHandler(&logs, nil))
			s.ctx = t.Context()
			rec := &workerRecordingNotifier{}
			s.notifier = rec

			older := time.Now().UTC().Add(-time.Hour)
			newer := time.Now().UTC()
			// B is the live process, with a task in flight.
			s.handleWorkerMessage(registerMsgStamped(t, workerID, "B", newer))
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("setup: task = %q after B registered, want running", got)
			}
			events := len(rec.workers)
			logs.Reset()

			late := registerMsgStamped(t, workerID, "A", older)
			s.handleWorkerMessage(late)

			if !late.acked || late.nacked {
				t.Fatalf("stale registration acked=%v nacked=%v, want acked and not nacked", late.acked, late.nacked)
			}
			if got, err := st.GetWorker(t.Context(), workerID); err != nil || got.InstanceID != "B" {
				t.Fatalf("stored worker = (%q, %v), want instance B (not rolled back)", got.InstanceID, err)
			}
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("task = %q after the stale registration, want still running", got)
			}
			if len(rec.workers) != events {
				t.Fatalf("a stale registration announced a worker event: %+v", rec.workers[events:])
			}
			out := logs.String()
			for _, want := range []string{
				"level=INFO", "scheduler: stale registration — discarding", workerID,
				"instance_id=A", "stored_instance_id=B", "broker_at=", "stored_broker_at=",
				older.Format("2006-01-02T15:04:05"), newer.Format("2006-01-02T15:04:05"),
			} {
				if !strings.Contains(out, want) {
					t.Errorf("log missing %q:\n%s", want, out)
				}
			}
			if strings.Contains(out, "reclaim") {
				t.Errorf("a stale registration logged a reclaim:\n%s", out)
			}

			// B's reconnect registration reclaims nothing.
			b := registerMsgStamped(t, workerID, "B", newer.Add(time.Second))
			logs.Reset()
			s.handleWorkerMessage(b)
			if !b.acked || strings.Contains(logs.String(), "reclaim") {
				t.Fatalf("B re-register acked=%v, log:\n%s", b.acked, logs.String())
			}
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("task = %q after B's re-register, want still running", got)
			}
		})
	}
}

// TestHandleRegister_UnknownStartTimeFieldIgnored pins that a registration's
// payload cannot order it: a field the protocol does not define (here
// instance_started_at, a worker start time in 1970) is ignored when the message
// is decoded, so the restarted process is accepted because the broker stamped
// its message later, and its predecessor's tasks are reclaimed as for any
// restart.
func TestHandleRegister_UnknownStartTimeFieldIgnored(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, taskID, _ := seedStaleWorkerWithTask(t, st, 0)
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.ctx = t.Context()

			t1 := time.Now().UTC().Add(-time.Minute)
			s.handleWorkerMessage(registerMsgStamped(t, workerID, "B", t1))
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("setup: task = %q, want running", got)
			}

			var payload map[string]any
			if err := json.Unmarshal(registerMsg(t, workerID, "C").data, &payload); err != nil {
				t.Fatal(err)
			}
			payload["instance_started_at"] = "1970-01-01T00:00:00Z"
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			restart := &fakeJSMsg{subject: bus.WorkerRegisterSubject(workerID), data: raw, stamp: t1.Add(time.Minute)}
			// The task-status consumer has applied everything up to the
			// restart, so its reclaim does not wait (taskstatuswait.go).
			s.ingestTask.marker(restart.stamp)
			s.handleWorkerMessage(restart)

			if !restart.acked {
				t.Fatal("the skewed process's registration was not acked")
			}
			if got, err := st.GetWorker(t.Context(), workerID); err != nil || got.InstanceID != "C" {
				t.Fatalf("stored worker = (%q, %v), want the later-stamped instance C", got.InstanceID, err)
			}
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusReady {
				t.Fatalf("task = %q after the restart, want ready (reclaimed)", got)
			}
		})
	}
}

// heartbeatMsgStamped is workerID's heartbeat, timed at by the worker's clock,
// as the broker delivered it: stamp is the JetStream timestamp of the message
// (zero for none).
func heartbeatMsgStamped(t *testing.T, workerID string, at, stamp time.Time) *fakeJSMsg {
	t.Helper()
	return &fakeJSMsg{
		subject: bus.WorkerHeartbeatSubject(workerID), stamp: stamp,
		data: workerMsgJSON(t, protocol.HeartbeatMsg{
			Version: protocol.ProtocolVersion, Type: protocol.TypeHeartbeat, WorkerID: workerID, At: at,
		}),
	}
}

// TestHandleHeartbeat_OrderedByBrokerStampNotWorkerClock pins that heartbeats
// are ordered and timed by the broker's stream timestamp, not the worker's: a
// heartbeat whose worker time is ten minutes earlier but whose broker stamp is
// later is recorded at its broker stamp, while a late redelivery the broker
// stamped earlier is acked and ignored, though its own timestamp is the newest
// of the three.
func TestHandleHeartbeat_OrderedByBrokerStampNotWorkerClock(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0)
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.ctx = t.Context()
			stamp := time.Now().UTC()
			first := heartbeatMsgStamped(t, workerID, stamp, stamp)
			s.handleWorkerMessage(first)

			stepped := stamp.Add(-10 * time.Minute)
			back := heartbeatMsgStamped(t, workerID, stepped, stamp.Add(time.Second))
			s.handleWorkerMessage(back)
			late := heartbeatMsgStamped(t, workerID, stamp.Add(time.Hour), stamp.Add(-time.Second))
			s.handleWorkerMessage(late)

			for _, m := range []*fakeJSMsg{first, back, late} {
				if !m.acked || m.nacked {
					t.Fatalf("heartbeat acked=%v nacked=%v, want acked", m.acked, m.nacked)
				}
			}
			got, err := st.GetWorker(t.Context(), workerID)
			if want := stamp.Add(time.Second); err != nil || got.LastHeartbeatAt == nil || !got.LastHeartbeatAt.Equal(want) {
				t.Fatalf("GetWorker = (last heartbeat %v, %v), want the broker stamp %v, not the worker's %v",
					got.LastHeartbeatAt, err, want, stepped)
			}
			if want := stamp.Add(time.Second); got.HeartbeatBrokerAt == nil || !got.HeartbeatBrokerAt.Equal(want) {
				t.Fatalf("HeartbeatBrokerAt = %v, want %v", got.HeartbeatBrokerAt, want)
			}
		})
	}
}

// TestHandleHeartbeat_StartedAtFromUptime pins that a heartbeat dates the
// worker's process from the uptime it reports, measured back from the broker's
// stamp so the worker's clock is never read; and that an uptime that is not a
// usable duration (none, negative, or past maxReportedUptime) is ignored, the
// heartbeat itself still recorded.
func TestHandleHeartbeat_StartedAtFromUptime(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0)
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.ctx = t.Context()
			send := func(stamp time.Time, uptime float64) *time.Time {
				t.Helper()
				m := heartbeatMsgStamped(t, workerID, stamp.Add(-10*time.Minute), stamp)
				m.data = workerMsgJSON(t, protocol.HeartbeatMsg{
					Version: protocol.ProtocolVersion, Type: protocol.TypeHeartbeat, WorkerID: workerID,
					At: stamp.Add(-10 * time.Minute), UptimeSeconds: uptime,
				})
				s.handleWorkerMessage(m)
				if !m.acked || m.nacked {
					t.Fatalf("heartbeat (uptime %v) acked=%v nacked=%v, want acked", uptime, m.acked, m.nacked)
				}
				got, err := st.GetWorker(t.Context(), workerID)
				if err != nil || got.HeartbeatBrokerAt == nil || !got.HeartbeatBrokerAt.Equal(stamp) {
					t.Fatalf("heartbeat (uptime %v) not recorded: HeartbeatBrokerAt = %v, err %v", uptime, got.HeartbeatBrokerAt, err)
				}
				return got.StartedAt
			}

			stamp := time.Now().UTC().Truncate(time.Microsecond)
			want := stamp.Add(-90 * time.Second)
			if got := send(stamp, 90); got == nil || !got.Equal(want) {
				t.Fatalf("StartedAt = %v, want the broker stamp less the uptime, %v", got, want)
			}
			for i, uptime := range []float64{0, -5, maxReportedUptime.Seconds() + 1} {
				later := stamp.Add(time.Duration(i+1) * time.Second)
				if got := send(later, uptime); got == nil || !got.Equal(want) {
					t.Fatalf("uptime %v: StartedAt = %v, want %v kept", uptime, got, want)
				}
			}
		})
	}
}

// TestHandleHeartbeat_NoBrokerMetadataRecordedUnordered pins the fallback: a
// heartbeat whose metadata cannot be read, or carries no timestamp, is recorded
// unordered at the server's receipt time (never the worker's), keeps the
// recorded stamp, and says so at Debug.
func TestHandleHeartbeat_NoBrokerMetadataRecordedUnordered(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0)
			var logs bytes.Buffer
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			s.ctx = t.Context()
			stamp := time.Now().UTC()
			s.handleWorkerMessage(heartbeatMsgStamped(t, workerID, stamp, stamp))

			noTime := heartbeatMsgStamped(t, workerID, stamp.Add(-time.Minute), time.Time{})
			s.handleWorkerMessage(noTime)
			broken := heartbeatMsgStamped(t, workerID, stamp.Add(-2*time.Minute), time.Time{})
			broken.metaErr = errors.New("no metadata")
			before := time.Now().UTC()
			s.handleWorkerMessage(broken)
			after := time.Now().UTC()

			for _, m := range []*fakeJSMsg{noTime, broken} {
				if !m.acked || m.nacked {
					t.Fatalf("unordered heartbeat acked=%v nacked=%v, want acked", m.acked, m.nacked)
				}
			}
			got, err := st.GetWorker(t.Context(), workerID)
			if err != nil || got.LastHeartbeatAt == nil || got.LastHeartbeatAt.Before(before) || got.LastHeartbeatAt.After(after) {
				t.Fatalf("GetWorker = (last heartbeat %v, %v), want the receipt time in [%v, %v]",
					got.LastHeartbeatAt, err, before, after)
			}
			if got.HeartbeatBrokerAt == nil || !got.HeartbeatBrokerAt.Equal(stamp) {
				t.Fatalf("HeartbeatBrokerAt = %v, want the earlier stamp %v kept", got.HeartbeatBrokerAt, stamp)
			}
			if out := logs.String(); !strings.Contains(out, "worker.heartbeat message has no broker metadata") {
				t.Errorf("no Debug line for the unreadable metadata:\n%s", out)
			}
		})
	}
}

// TestHandleHeartbeat_WorkerClockBehindStaysOnline pins that liveness does not
// depend on the worker's clock: a worker whose clock runs ten minutes behind,
// far past the heartbeat timeout, stays online through a sweep and keeps its
// running task, whether the heartbeat carries a broker stamp or not.
func TestHandleHeartbeat_WorkerClockBehindStaysOnline(t *testing.T) {
	for _, stamped := range []bool{true, false} {
		for name, st := range raceBackends(t) {
			t.Run(fmt.Sprintf("%s/stamped=%v", name, stamped), func(t *testing.T) {
				workerID, taskID, _ := seedStaleWorkerWithTask(t, st, time.Hour)
				s := newMetricsScheduler(st, &recordBus{}, "farm-1")
				s.ctx = t.Context()
				now := time.Now().UTC()
				var stamp time.Time
				if stamped {
					stamp = now
				}
				hb := heartbeatMsgStamped(t, workerID, now.Add(-10*time.Minute), stamp)
				s.handleWorkerMessage(hb)
				if !hb.acked {
					t.Fatalf("heartbeat acked=%v nacked=%v, want acked", hb.acked, hb.nacked)
				}

				s.sweepStaleWorkers(t.Context())

				if got := workerStatus(t, st, workerID); got != store.WorkerStatusOnline {
					t.Errorf("worker status = %q, want online: its heartbeat just arrived", got)
				}
				if got := taskStatus(t, st, taskID); got != store.TaskStatusRunning {
					t.Errorf("task status = %q, want running (not reclaimed)", got)
				}
			})
		}
	}
}

// TestHandleRegister_NoBrokerMetadataAppliesUnordered pins the fallback: a
// message whose metadata cannot be read, or carries no timestamp, is applied
// unordered, and records no stamp.
func TestHandleRegister_NoBrokerMetadataAppliesUnordered(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0) // gives the worker a farm to join
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.ctx = t.Context()
			stamped := time.Now().UTC()
			s.handleWorkerMessage(registerMsgStamped(t, workerID, "A", stamped))

			noTime := registerMsg(t, workerID, "B") // zero timestamp
			s.handleWorkerMessage(noTime)
			broken := registerMsg(t, workerID, "C")
			broken.metaErr = errors.New("no metadata")
			s.handleWorkerMessage(broken)

			for _, m := range []*fakeJSMsg{noTime, broken} {
				if !m.acked || m.nacked {
					t.Fatalf("unordered registration acked=%v nacked=%v, want acked", m.acked, m.nacked)
				}
			}
			got, err := st.GetWorker(t.Context(), workerID)
			if err != nil || got.InstanceID != "C" {
				t.Fatalf("stored worker = (%q, %v), want instance C", got.InstanceID, err)
			}
			if got.RegistrationBrokerAt == nil || !got.RegistrationBrokerAt.Equal(stamped) {
				t.Fatalf("RegistrationBrokerAt = %v, want the earlier stamp %v kept", got.RegistrationBrokerAt, stamped)
			}
		})
	}
}

// TestRestartedWorkerHasItsTasksReclaimed pins end to end that a worker that
// restarts and re-registers within WorkerTimeout does not leave its previous
// process's task running forever. The reclaim is reported through
// reclaimOfflineWorkerTasks, so a parked lease waiter is woken for the task
// that came back to ready, and every registration's worker event carries the
// status of the row the store returned (online here).
func TestRestartedWorkerHasItsTasksReclaimed(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, taskID, _ := seedStaleWorkerWithTask(t, st, 0)
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.ctx = t.Context()
			rec := &workerRecordingNotifier{}
			s.notifier = rec

			s.handleWorkerMessage(registerMsg(t, workerID, "p1"))
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("after the first instance register: task = %q, want running", got)
			}
			s.handleWorkerMessage(registerMsg(t, workerID, "p1")) // reconnect
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusRunning {
				t.Fatalf("after a reconnect: task = %q, want running", got)
			}

			woke := parkWaiter(t, s, "queue-1")
			restart := registerMsg(t, workerID, "p2")
			s.handleWorkerMessage(restart) // restart
			if !restart.acked {
				t.Fatal("the restart registration was not acked")
			}
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusReady {
				t.Fatalf("after a restart: task = %q, want ready", got)
			}
			select {
			case got := <-woke:
				if !got {
					t.Fatal("parked lease waiter not woken by the restart reclaim")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("parked lease waiter never returned after the restart reclaim")
			}

			if len(rec.workers) != 3 {
				t.Fatalf("worker events = %+v, want one per registration (3)", rec.workers)
			}
			for i, e := range rec.workers {
				if e.WorkerID != workerID || e.Status != string(store.WorkerStatusOnline) {
					t.Errorf("worker event %d = %+v, want %s online", i, e, workerID)
				}
			}
		})
	}
}

// registerStatusSt returns, from RegisterWorker, the stored row marked
// disabled, standing in for a store that keeps a disabled flag the
// registration did not ask for (a disabled worker stays disabled).
type registerStatusSt struct {
	store.Store
}

func (r *registerStatusSt) RegisterWorker(ctx context.Context, w store.Worker) (store.Worker, store.Registration, error) {
	out, reclaimed, err := r.Store.RegisterWorker(ctx, w)
	out.Disabled = true
	return out, reclaimed, err
}

// TestHandleWorkerRegister_EventCarriesTheStoredStatus pins that the register
// handler's worker event reports the effective status of the row
// RegisterWorker returned, not the "online" the registration asked for.
func TestHandleWorkerRegister_EventCarriesTheStoredStatus(t *testing.T) {
	st := &registerStatusSt{Store: newCheckedFake(t)}
	s := newMetricsScheduler(st, &recordBus{}, "")
	rec := &workerRecordingNotifier{}
	s.notifier = rec

	s.handleWorkerMessage(registerMsg(t, "w-1", "p1"))

	if len(rec.workers) != 1 || rec.workers[0].Status != string(store.WorkerStatusDisabled) {
		t.Fatalf("worker events = %+v, want one carrying the stored status %q", rec.workers, store.WorkerStatusDisabled)
	}
}

// leaseAs sends one lease request for workerID on q1 carrying instance, and
// returns the assigned task IDs and how long the handler took to answer.
func leaseAs(t *testing.T, s *Scheduler, workerID, instance string) ([]string, time.Duration) {
	t.Helper()
	rep, took := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: workerID, InstanceID: instance})
	ids := make([]string, 0, len(rep.Assignments))
	for _, a := range rep.Assignments {
		var m protocol.AssignMsg
		if err := json.Unmarshal(a, &m); err != nil {
			t.Fatalf("unmarshal assignment: %v", err)
		}
		ids = append(ids, m.TaskID)
	}
	return ids, took
}

// leaseReplyAs sends req on queue q1 and returns the decoded reply and how long
// the handler took to answer.
func leaseReplyAs(t *testing.T, s *Scheduler, req protocol.LeaseRequest) (protocol.LeaseReply, time.Duration) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal lease request: %v", err)
	}
	start := time.Now()
	raw := s.handleLeaseRequest(req.WorkerID, "q1", body)
	took := time.Since(start)
	var rep protocol.LeaseReply
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal lease reply %s: %v", raw, err)
	}
	return rep, took
}

func mustRegisterInstance(t *testing.T, st store.Store, w store.Worker, instance string) []store.Task {
	t.Helper()
	w.InstanceID = instance
	now := time.Now().UTC()
	w.LastHeartbeatAt = &now
	_, reg, err := st.RegisterWorker(t.Context(), w)
	if err != nil {
		t.Fatalf("RegisterWorker(%q): %v", instance, err)
	}
	return reg.Reclaimed
}

// TestLeaseFromUnregisteredWorkerIsHeldForTheRefusalDelay pins that a worker
// the store does not hold yet (its registration is still in the consumer's
// backlog, or was lost) is answered with no work only after leaseRefusalDelay.
// The worker's lease loop re-requests as soon as a reply arrives, so an
// immediate answer spins it, and each spin costs a store read: with hundreds
// of workers waiting to register, those reads take the store's connections
// from the registrations themselves.
func TestLeaseFromUnregisteredWorkerIsHeldForTheRefusalDelay(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.ctx = t.Context()
			s.leaseHoldTimeout = 30 * time.Second // a park would show as a slow answer
			s.leaseRefusalDelay = 50 * time.Millisecond

			assertLeaseRefusedAfterDelay(t, s, "never-registered")
		})
	}
}

// unreadableWorkerStore fails every GetWorker with an error other than
// store.ErrNotFound, as a store that cannot be reached does.
type unreadableWorkerStore struct {
	store.Store
}

func (unreadableWorkerStore) GetWorker(context.Context, string) (store.Worker, error) {
	return store.Worker{}, errors.New("connection refused")
}

// TestLeaseWhenTheWorkerCannotBeReadIsHeldForTheRefusalDelay pins that a store
// read error is answered like an unregistered worker: no work, after
// leaseRefusalDelay. Answered at once, every worker in the farm would spin
// against a store that is already failing.
func TestLeaseWhenTheWorkerCannotBeReadIsHeldForTheRefusalDelay(t *testing.T) {
	s := newMetricsScheduler(unreadableWorkerStore{Store: newCheckedFake(t)}, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 30 * time.Second
	s.leaseRefusalDelay = 50 * time.Millisecond

	assertLeaseRefusedAfterDelay(t, s, "w-1")
}

// assertLeaseRefusedAfterDelay sends one lease request for workerID and
// fails unless it is answered with no work, no sooner than s.leaseRefusalDelay
// and well short of s.leaseHoldTimeout (a parked request would take that long).
func assertLeaseRefusedAfterDelay(t *testing.T, s *Scheduler, workerID string) {
	t.Helper()
	got, took := leaseAs(t, s, workerID, "p1")
	if len(got) != 0 {
		t.Fatalf("lease for %s = %v, want no assignments", workerID, got)
	}
	if took < s.leaseRefusalDelay {
		t.Fatalf("lease for %s answered in %v, want at least the refusal delay %v", workerID, took, s.leaseRefusalDelay)
	}
	if took > 5*time.Second {
		t.Fatalf("lease for %s took %v: the refusal parked instead of answering after the delay", workerID, took)
	}
}

// TestLeaseHeldBackUntilARestartedProcessRegisters pins the lease side of the
// restart reclaim: a restarted worker process can ask for work before the server has consumed its new registration, and a task leased to it
// then would be handed back to ready by that registration's reclaim (which
// matches by worker ID) while the process runs it. A request whose instance ID
// differs from the stored one is answered with no work, held for
// leaseRefusalDelay (so the worker's lease loop cannot spin) but not parked, and
// without touching a task; one whose ID matches, or that carries none, is
// served; and once the new registration lands the new process is served, and
// what it leases is not reclaimed by a later re-register of the same process.
func TestLeaseHeldBackUntilARestartedProcessRegisters(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.ctx = t.Context()
			s.cfg.AssignBatchSize = 1             // one task per served request
			s.leaseHoldTimeout = 30 * time.Second // a park would show as a slow answer
			s.leaseRefusalDelay = 50 * time.Millisecond
			one := 1
			w, ids := seedLeaseFixture(t, st, []*int{&one, &one, &one})
			if r := mustRegisterInstance(t, st, w, "p1"); len(r) != 0 {
				t.Fatalf("first instance register reclaimed %d", len(r))
			}

			// A process whose registration has not landed: no work, held for
			// the refusal delay (so its lease loop cannot spin) but not parked.
			got, took := leaseAs(t, s, w.ID, "p2")
			if len(got) != 0 {
				t.Fatalf("lease as p2 before its registration = %v, want no assignments", got)
			}
			if took < s.leaseRefusalDelay {
				t.Fatalf("lease as p2 answered in %v, want at least the refusal delay %v", took, s.leaseRefusalDelay)
			}
			if took > 5*time.Second {
				t.Fatalf("lease as p2 took %v: the refusal parked instead of answering after the delay", took)
			}
			for _, id := range ids {
				if task := mustTaskOf(t, st, id); task.Status != store.TaskStatusReady || task.AssignedWorkerID != "" {
					t.Fatalf("task %s = %q on %q after the refused lease, want ready and unassigned", id, task.Status, task.AssignedWorkerID)
				}
				attempts, err := st.ListTaskAttempts(t.Context(), id)
				if err != nil {
					t.Fatalf("ListTaskAttempts: %v", err)
				}
				if len(attempts) != 0 {
					t.Fatalf("task %s has %d attempts after the refused lease, want 0", id, len(attempts))
				}
			}

			// The registered process, and a worker that sends no ID: served.
			if got, _ := leaseAs(t, s, w.ID, "p1"); len(got) != 1 {
				t.Fatalf("lease as the registered p1 = %v, want one assignment", got)
			}
			if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 1 {
				t.Fatalf("lease with no instance ID = %v, want one assignment", got)
			}

			// p2's registration lands: the two tasks leased before it belong to
			// the previous process and are reclaimed; then p2 is served.
			if r := mustRegisterInstance(t, st, w, "p2"); len(r) != 2 {
				t.Fatalf("p2 register reclaimed %d, want the 2 tasks leased before it", len(r))
			}
			fresh, _ := leaseAs(t, s, w.ID, "p2")
			if len(fresh) != 1 {
				t.Fatalf("lease as p2 after its registration = %v, want one assignment", fresh)
			}
			// A reconnect re-register of p2 reclaims nothing: the task p2 leased
			// stays with it.
			if r := mustRegisterInstance(t, st, w, "p2"); len(r) != 0 {
				t.Fatalf("p2 re-register reclaimed %+v, want nothing", r)
			}
			if task := mustTaskOf(t, st, fresh[0]); task.Status != store.TaskStatusAssigned || task.AssignedWorkerID != w.ID {
				t.Fatalf("p2's task = %q on %q, want still assigned to %s", task.Status, task.AssignedWorkerID, w.ID)
			}
		})
	}
}

// TestParkedLeaseFromASupersededProcessGetsNoWork pins the same rule on
// the parked path: a request that parked while its process was the registered
// one, and is woken after another process of the worker has registered, gets
// no work, so a reclaimed task is not handed to the process that is gone.
func TestParkedLeaseFromASupersededProcessGetsNoWork(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			s := newMetricsScheduler(st, &recordBus{}, "f1")
			s.ctx = t.Context()
			s.leaseHoldTimeout = 30 * time.Second
			one := 1
			w, ids := seedLeaseFixture(t, st, []*int{&one})
			mustRegisterInstance(t, st, w, "p1")
			if got, _ := leaseAs(t, s, w.ID, "p1"); len(got) != 1 {
				t.Fatalf("lease as p1 = %v, want the one task", got)
			}

			// p1 asks again with nothing ready, and parks. The goroutine only
			// calls the handler; the reply is decoded on the test goroutine.
			req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID, InstanceID: "p1"})
			if err != nil {
				t.Fatalf("marshal lease request: %v", err)
			}
			done := make(chan []byte, 1)
			go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				parked := parkedOn(s.waiters, "q1")
				if parked > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("p1's second lease request never parked")
				}
				time.Sleep(time.Millisecond)
			}

			// p2 registers: p1's task is reclaimed to ready, and the parked
			// request is woken with work available.
			if r := mustRegisterInstance(t, st, w, "p2"); len(r) != 1 {
				t.Fatalf("p2 register reclaimed %d, want p1's task", len(r))
			}
			s.waiters.notifyAll()
			select {
			case raw := <-done:
				var rep protocol.LeaseReply
				if err := json.Unmarshal(raw, &rep); err != nil {
					t.Fatalf("unmarshal lease reply: %v", err)
				}
				if len(rep.Assignments) != 0 {
					t.Fatalf("woken lease from the superseded p1 = %s, want no assignments", raw)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the parked lease request never returned")
			}
			if task := mustTaskOf(t, st, ids[0]); task.Status != store.TaskStatusReady {
				t.Fatalf("reclaimed task = %q, want still ready", task.Status)
			}
		})
	}
}

// TestHeldLeaseRefusalEndsWithTheScheduler pins that the refusal's hold
// (leaseRefusalDelay) gives way to the scheduler's context: a request held
// when the scheduler shuts down is answered, empty, at once.
func TestHeldLeaseRefusalEndsWithTheScheduler(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.ctx = ctx
	s.leaseRefusalDelay = time.Minute
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})
	mustRegisterInstance(t, st, w, "p1")

	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID, InstanceID: "p2"})
	if err != nil {
		t.Fatalf("marshal lease request: %v", err)
	}
	done := make(chan []byte, 1)
	go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
	time.Sleep(20 * time.Millisecond) // let the request reach its hold
	cancel()

	select {
	case raw := <-done:
		var rep protocol.LeaseReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("unmarshal lease reply: %v", err)
		}
		if len(rep.Assignments) != 0 {
			t.Fatalf("held refusal answered %s, want no assignments", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a held refusal did not return when the scheduler's context ended")
	}
	if task := mustTaskOf(t, st, ids[0]); task.Status != store.TaskStatusReady {
		t.Fatalf("task = %q, want still ready", task.Status)
	}
}

// TestDisabledWorkerGetsNoWork pins that the lease path honors disable, which
// docs/api.md says "stops new assignments". The refusal is held for
// leaseHoldTimeout, as an idle worker's request is parked: a worker re-requests
// the moment a reply arrives and can stay disabled for days, so an instant
// empty reply would spin its lease loop against the broker and the store for
// that long, and the short leaseRefusalDelay would still have it ask about once
// a second per queue.
func TestDisabledWorkerGetsNoWork(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 200 * time.Millisecond
	s.leaseRefusalDelay = time.Millisecond // a refusal on this delay would show as a fast answer
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})
	if _, err := st.SetWorkerDisabled(t.Context(), w.ID, true, ""); err != nil {
		t.Fatalf("SetWorkerDisabled: %v", err)
	}
	got, took := leaseAs(t, s, w.ID, "")
	if len(got) != 0 {
		t.Fatalf("assignments = %v, want none for a disabled worker", got)
	}
	if took < s.leaseHoldTimeout {
		t.Fatalf("refusal answered in %v, want it held for the lease hold %v", took, s.leaseHoldTimeout)
	}
	if took > 5*time.Second {
		t.Fatalf("refusal took %v, want about the lease hold %v", took, s.leaseHoldTimeout)
	}
	if task := mustTaskOf(t, st, ids[0]); task.Status != store.TaskStatusReady || task.AssignedWorkerID != "" {
		t.Fatalf("task = %q on %q, want ready and unassigned (not leased)", task.Status, task.AssignedWorkerID)
	}
	attempts, err := st.ListTaskAttempts(t.Context(), ids[0])
	if err != nil {
		t.Fatalf("ListTaskAttempts: %v", err)
	}
	if len(attempts) != 0 {
		t.Fatalf("task has %d attempts after the refused lease, want 0", len(attempts))
	}
}

// TestLeaseRequestWithNoWorkLogsItsPark pins the Debug line a lease request
// that finds nothing to lease logs as it parks, naming the worker and the
// queue: the one positive sign, from outside the process, that a worker's
// request is outstanding. A request that is leased work parks nothing and logs
// nothing.
func TestLeaseRequestWithNoWorkLogsItsPark(t *testing.T) {
	st := newCheckedFake(t)
	var logs lockedBuffer
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s.ctx = t.Context()
	s.leaseHoldTimeout = 50 * time.Millisecond
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})

	const parked = "scheduler: no work for the lease request; parking it"
	if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("assignments = %v, want %v", got, ids)
	}
	if strings.Contains(logs.String(), parked) {
		t.Fatalf("a request that was leased work logged a park:\n%s", logs.String())
	}
	if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 0 {
		t.Fatalf("assignments = %v, want none", got)
	}
	out := logs.String()
	for _, want := range []string{"level=DEBUG", parked, "worker_id=" + w.ID, "queue_id=q1"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
}

// TestEnablingAWorkerWakesItsHeldLease pins the other half of holding a
// disabled worker's request for the whole lease hold: enabling the worker wakes
// the held request, which is then leased the ready task at once. A wake while
// the worker is still disabled leases nothing.
func TestEnablingAWorkerWakesItsHeldLease(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 30 * time.Second // only a wake can answer within the test
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})
	if _, err := st.SetWorkerDisabled(t.Context(), w.ID, true, ""); err != nil {
		t.Fatalf("SetWorkerDisabled: %v", err)
	}

	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
	if err != nil {
		t.Fatalf("marshal lease request: %v", err)
	}
	held := func() chan []byte {
		t.Helper()
		done := make(chan []byte, 1)
		go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
		deadline := time.Now().Add(5 * time.Second)
		for {
			parked := parkedOn(s.disabledWaiters, w.ID)
			if parked > 0 {
				return done
			}
			if time.Now().After(deadline) {
				t.Fatal("the disabled worker's lease request was never held")
			}
			time.Sleep(time.Millisecond)
		}
	}
	answer := func(done chan []byte) []string {
		t.Helper()
		var raw []byte
		select {
		case raw = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("a woken lease request was not answered")
		}
		var rep protocol.LeaseReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("unmarshal lease reply: %v", err)
		}
		ids := make([]string, 0, len(rep.Assignments))
		for _, a := range rep.Assignments {
			var m protocol.AssignMsg
			if err := json.Unmarshal(a, &m); err != nil {
				t.Fatalf("unmarshal assignment: %v", err)
			}
			ids = append(ids, m.TaskID)
		}
		return ids
	}

	// Woken while still disabled: no work.
	done := held()
	s.WakeWorker(w.ID)
	if got := answer(done); len(got) != 0 {
		t.Fatalf("woken while disabled: assignments = %v, want none", got)
	}

	// Enabled, then woken: the ready task, at once.
	done = held()
	if _, err := st.SetWorkerDisabled(t.Context(), w.ID, false, ""); err != nil {
		t.Fatalf("SetWorkerDisabled(false): %v", err)
	}
	s.WakeWorker(w.ID)
	if got := answer(done); len(got) != 1 || got[0] != ids[0] {
		t.Fatalf("woken after enable: assignments = %v, want [%s]", got, ids[0])
	}
}

// TestParkedLeaseOfAWorkerDisabledMeanwhileGetsNoWork pins the same rule
// on the parked path: a request that parked while its worker was online, and is
// woken after an operator disabled the worker, gets no work even though a task
// is ready and the worker has the cores for it.
func TestParkedLeaseOfAWorkerDisabledMeanwhileGetsNoWork(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 30 * time.Second
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})

	// The worker takes the one ready task, so its next request finds nothing
	// ready and parks. It is online and has three cores free, so the only thing
	// that can keep it from the task added below is its status.
	if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 1 {
		t.Fatalf("first lease = %v, want the one task", got)
	}
	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
	if err != nil {
		t.Fatalf("marshal lease request: %v", err)
	}
	done := make(chan []byte, 1)
	go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		parked := parkedOn(s.waiters, "q1")
		if parked > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second lease request never parked")
		}
		time.Sleep(time.Millisecond)
	}

	// While it is parked the worker is disabled and a new task becomes ready:
	// a second job, like the first, is submitted to the queue.
	if _, err := st.SetWorkerDisabled(t.Context(), w.ID, true, ""); err != nil {
		t.Fatalf("SetWorkerDisabled: %v", err)
	}
	held := mustTaskOf(t, st, ids[0])
	heldJob, heldStep := mustJob(t, st, held.JobID), mustStep(t, st, held.StepID)
	heldJob.ID, heldStep.ID = uuid.NewString(), uuid.NewString()
	heldStep.JobID = heldJob.ID
	fresh := store.Task{
		ID: "t-after-disable", JobID: heldJob.ID, StepID: heldStep.ID,
		Name: "t", Status: store.TaskStatusReady, Parameters: map[string]string{},
		RequiredCores: &one,
	}
	storetest.Submit(t, st, store.JobSubmission{Job: heldJob, Steps: []store.Step{heldStep}, Tasks: []store.Task{fresh}})
	s.waiters.notifyAll()

	select {
	case raw := <-done:
		var rep protocol.LeaseReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("unmarshal lease reply: %v", err)
		}
		if len(rep.Assignments) != 0 {
			t.Fatalf("woken lease of a disabled worker = %s, want no assignments", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the parked lease request never returned")
	}
	if task := mustTaskOf(t, st, fresh.ID); task.Status != store.TaskStatusReady {
		t.Fatalf("task = %q, want ready (not leased to the disabled worker)", task.Status)
	}
}

// TestDeregisterOfADisabledWorkerSaysDisabled pins that a graceful deregister
// of a disabled worker still reclaims its task, the store keeps the worker
// disabled, and the worker event says so rather than announcing an offline the
// row does not hold.
func TestDeregisterOfADisabledWorkerSaysDisabled(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, taskID, _ := seedStaleWorkerWithTask(t, st, 0)
			if _, err := st.SetWorkerDisabled(t.Context(), workerID, true, ""); err != nil {
				t.Fatalf("SetWorkerDisabled: %v", err)
			}
			rec := &workerRecordingNotifier{}
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.notifier = rec
			s.ctx = t.Context()
			msg := &fakeJSMsg{subject: bus.WorkerDeregisterSubject(workerID), data: workerMsgJSON(t, protocol.DeregisterMsg{
				Version: protocol.ProtocolVersion, Type: protocol.TypeDeregister, WorkerID: workerID,
			})}
			s.handleWorkerMessage(msg)
			if !msg.acked {
				t.Fatal("the deregister was not acked")
			}
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusReady {
				t.Fatalf("task = %q, want ready (reclaimed)", got)
			}
			w, err := st.GetWorker(t.Context(), workerID)
			if err != nil {
				t.Fatalf("GetWorker: %v", err)
			}
			if w.Status != store.WorkerStatusOffline || !w.Disabled {
				t.Fatalf("worker = %q disabled=%v, want offline and still disabled", w.Status, w.Disabled)
			}
			if len(rec.workers) != 1 || rec.workers[0].WorkerID != workerID || rec.workers[0].Status != string(store.WorkerStatusDisabled) {
				t.Fatalf("worker events = %+v, want one saying %s is disabled", rec.workers, workerID)
			}
		})
	}
}

// TestDeregisterOfAnOnlineWorkerSaysOffline is the control for the test
// above: the deregister event reads the stored status, which for any worker
// that is not disabled is offline.
func TestDeregisterOfAnOnlineWorkerSaysOffline(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0)
			rec := &workerRecordingNotifier{}
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.notifier = rec
			s.ctx = t.Context()
			s.handleWorkerMessage(&fakeJSMsg{subject: bus.WorkerDeregisterSubject(workerID), data: workerMsgJSON(t, protocol.DeregisterMsg{
				Version: protocol.ProtocolVersion, Type: protocol.TypeDeregister, WorkerID: workerID,
			})})
			if len(rec.workers) != 1 || rec.workers[0].Status != string(store.WorkerStatusOffline) {
				t.Fatalf("worker events = %+v, want one saying offline", rec.workers)
			}
		})
	}
}

// TestRegisterOfADisabledWorkerSaysDisabled pins the registration half end to
// end, on the real stores rather than a stand-in: a disabled worker that
// re-registers (any NATS reconnect) stays disabled, and the worker event
// carries that, not the online the registration asked for.
func TestRegisterOfADisabledWorkerSaysDisabled(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, _, _ := seedStaleWorkerWithTask(t, st, 0)
			if _, err := st.SetWorkerDisabled(t.Context(), workerID, true, ""); err != nil {
				t.Fatalf("SetWorkerDisabled: %v", err)
			}
			rec := &workerRecordingNotifier{}
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.notifier = rec
			s.ctx = t.Context()
			msg := registerMsg(t, workerID, "")
			s.handleWorkerMessage(msg)
			if !msg.acked {
				t.Fatal("the registration was not acked")
			}
			w, err := st.GetWorker(t.Context(), workerID)
			if err != nil {
				t.Fatalf("GetWorker: %v", err)
			}
			if w.Status != store.WorkerStatusOnline || !w.Disabled {
				t.Fatalf("worker = %q disabled=%v, want online and still disabled", w.Status, w.Disabled)
			}
			if len(rec.workers) != 1 || rec.workers[0].Status != string(store.WorkerStatusDisabled) {
				t.Fatalf("worker events = %+v, want one saying disabled", rec.workers)
			}
		})
	}
}

// TestSweepReclaimsADeadDisabledWorkerWithoutAnOfflineEvent pins that a
// disabled worker that dies holding a task has the task reclaimed by the
// heartbeat sweep and goes offline underneath, but stays disabled, so its one
// worker event carries its effective status, disabled, never offline.
func TestSweepReclaimsADeadDisabledWorkerWithoutAnOfflineEvent(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			workerID, taskID, _ := seedStaleWorkerWithTask(t, st, time.Hour)
			if _, err := st.SetWorkerDisabled(t.Context(), workerID, true, ""); err != nil {
				t.Fatalf("SetWorkerDisabled: %v", err)
			}
			rec := &workerRecordingNotifier{}
			s := newMetricsScheduler(st, &recordBus{}, "")
			s.notifier = rec
			s.sweepStaleWorkers(t.Context())
			if got := mustTaskOf(t, st, taskID).Status; got != store.TaskStatusReady {
				t.Fatalf("task = %q, want ready", got)
			}
			w, err := st.GetWorker(t.Context(), workerID)
			if err != nil {
				t.Fatalf("GetWorker: %v", err)
			}
			if w.Status != store.WorkerStatusOffline || !w.Disabled {
				t.Fatalf("worker = %q disabled=%v, want offline and still disabled", w.Status, w.Disabled)
			}
			if len(rec.workers) != 1 || rec.workers[0].Status != string(store.WorkerStatusDisabled) {
				t.Fatalf("worker events = %+v, want one saying disabled", rec.workers)
			}
		})
	}
}

// failSecondLeaseStore fails LeaseTask from its second call on.
type failSecondLeaseStore struct {
	store.Store

	calls int
}

func (s *failSecondLeaseStore) LeaseTask(ctx context.Context, req store.LeaseRequest) (store.LeaseResult, error) {
	s.calls++
	if s.calls > 1 {
		return store.LeaseResult{}, errors.New("injected lease failure")
	}
	return s.Store.LeaseTask(ctx, req)
}

// TestPartialLeaseBatchIsDelivered: a store error after the first lease of a
// batch does not drop the already-leased task for the reaper to find.
func TestPartialLeaseBatchIsDelivered(t *testing.T) {
	base := newCheckedFake(t)
	st := &failSecondLeaseStore{Store: base}
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.leaseHoldTimeout = 20 * time.Millisecond
	one := 1
	w, _ := seedLeaseFixture(t, base, []*int{&one, &one})
	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got protocol.LeaseReply
	if err := json.Unmarshal(s.handleLeaseRequest(w.ID, "q1", req), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.Assignments) != 1 {
		t.Fatalf("assignments = %d, want the 1 leased before the failure", len(got.Assignments))
	}
}

// TestPartialLeaseBatchIsDeliveredAfterPark is the same rule on the
// request that parked and was woken: the walk it makes also delivers the
// tasks leased before a store error rather than answering empty.
func TestPartialLeaseBatchIsDeliveredAfterPark(t *testing.T) {
	base := newCheckedFake(t)
	st := &failSecondLeaseStore{Store: base}
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	one := 1
	w, _ := seedLeaseFixture(t, base, []*int{&one, &one})
	got, v, _, walked := s.leaseAfterPark(t.Context(), w.ID, "")
	if !walked || len(got) != 1 {
		t.Fatalf("assignments after park = %d (walked %v), want the 1 leased before the failure", len(got), walked)
	}
	if !v.failed {
		t.Fatalf("verdict = %+v, want failed", v)
	}
}

// TestUnschedulableNoOpEmitsNoEvent pins that when the guarded write declines
// (the task was leased since the sweep read it), no stale "ready" event is
// sent.
func TestUnschedulableNoOpEmitsNoEvent(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			notifier := &recordingNotifier{}
			s := newStatusTestSchedulerWithNotifier(st, notifier)
			_, _, task, _ := seedStatusFixture(t, st, store.TaskStatusAssigned)
			stale := task
			stale.Status = store.TaskStatusReady // what the sweep read before the lease
			s.reconcileTaskSchedulability(t.Context(), stale, nil)
			if len(notifier.tasks) != 0 {
				t.Fatalf("task events = %+v, want none for a declined write", notifier.tasks)
			}
			if got := mustTaskOf(t, st, task.ID).UnschedulableReason; got != "" {
				t.Fatalf("reason = %q on a leased task, want empty", got)
			}
		})
	}
}

// TestUnschedulableWriteEmitsOneEvent is the positive side of
// [TestUnschedulableNoOpEmitsNoEvent]: when the guarded write lands on a
// task that is still ready, exactly one task event carries the new reason.
func TestUnschedulableWriteEmitsOneEvent(t *testing.T) {
	for name, st := range raceBackends(t) {
		t.Run(name, func(t *testing.T) {
			notifier := &recordingNotifier{}
			s := newStatusTestSchedulerWithNotifier(st, notifier)
			_, _, task, _ := seedStatusFixture(t, st, store.TaskStatusReady)
			s.reconcileTaskSchedulability(t.Context(), task, nil)
			if len(notifier.tasks) != 1 {
				t.Fatalf("task events = %+v, want exactly one for a written reason", notifier.tasks)
			}
			if e := notifier.tasks[0]; e.TaskID != task.ID || e.UnschedulableReason != "no online workers" {
				t.Fatalf("task event = %+v, want task %s with reason %q", e, task.ID, "no online workers")
			}
			if got := mustTaskOf(t, st, task.ID).UnschedulableReason; got != "no online workers" {
				t.Fatalf("reason = %q, want %q", got, "no online workers")
			}
		})
	}
}

// TestRepeatedInstanceRefusalsWarn pins the refusal diagnostics: a process
// refused because its registration has not landed is logged at Debug, and
// refusals in a row warn once they pass instanceRefusalWarnAfter, so a
// registration that never lands (lost, or a second live process under the same
// worker ID) shows at Warn. The warning is rate-limited per process, and a
// served request starts that process's count again.
func TestRepeatedInstanceRefusalsWarn(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	logs := &countingHandler{}
	s.logger = slog.New(logs)
	s.leaseRefusalDelay = time.Millisecond
	s.leaseHoldTimeout = time.Millisecond
	s.instanceRefusalWarnAfter = 3
	s.instanceRefusalWarnEvery = time.Hour
	w, _ := seedLeaseFixture(t, st, nil)
	mustRegisterInstance(t, st, w, "p1")

	refuse := func(instance string, times int) {
		t.Helper()
		for range times {
			if got, _ := leaseAs(t, s, w.ID, instance); len(got) != 0 {
				t.Fatalf("lease as %s = %v, want a refusal", instance, got)
			}
		}
	}

	refuse("p2", 2)
	if logs.warns != 0 {
		t.Fatalf("warns after 2 refusals = %d, want 0 (a registration can take that long)", logs.warns)
	}
	refuse("p2", 1)
	if logs.warns != 1 {
		t.Fatalf("warns after 3 refusals = %d, want 1", logs.warns)
	}
	refuse("p2", 5)
	if logs.warns != 1 {
		t.Fatalf("warns after 8 refusals = %d, want still 1 (rate-limited)", logs.warns)
	}

	// p3 is refused twice, then its registration lands and it is served, which
	// starts its count again: two more refusals after p1 re-registers are not
	// yet enough to warn.
	refuse("p3", 2)
	mustRegisterInstance(t, st, w, "p3")
	leaseAs(t, s, w.ID, "p3")
	mustRegisterInstance(t, st, w, "p1")
	refuse("p3", 2)
	if logs.warns != 1 {
		t.Fatalf("warns = %d, want 1: a served request restarts the process's count", logs.warns)
	}
}

// TestInstanceRefusalRunRestartsAfterServed pins that a process served once
// starts a fresh run of refusals when it is refused again, for example after
// another process re-registered over it: the in-use verdict needs a run of
// heartbeat_timeout from the new run's start, not from the old one's.
func TestInstanceRefusalRunRestartsAfterServed(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseRefusalDelay = time.Millisecond
	s.leaseHoldTimeout = time.Millisecond
	s.cfg.WorkerTimeout = 30 * time.Second
	w, _ := seedLeaseFixture(t, st, nil)
	mustRegisterInstance(t, st, w, "p1")
	start := time.Now().UTC().Add(time.Second)
	clock := start
	s.now = func() time.Time { return clock }

	refusal := func() *protocol.LeaseRefusal {
		t.Helper()
		rep, _ := leaseReplyAs(t, s, protocol.LeaseRequest{WorkerID: w.ID, InstanceID: "p2", ProtocolVersion: protocol.ProtocolVersion})
		if len(rep.Assignments) != 0 {
			t.Fatalf("lease as p2 leased %d tasks, want a refusal", len(rep.Assignments))
		}
		return rep.Refusal
	}

	if r := refusal(); r != nil {
		t.Fatalf("first refusal = %+v, want none", *r)
	}
	mustRegisterInstance(t, st, w, "p2")
	clock = start.Add(time.Second)
	leaseAs(t, s, w.ID, "p2") // served: ends p2's run
	mustRegisterInstance(t, st, w, "p1")
	beat := start.Add(40 * time.Second)
	if _, err := st.UpdateWorkerHeartbeat(t.Context(), w.ID, "p1", beat, &beat, nil, ""); err != nil {
		t.Fatalf("UpdateWorkerHeartbeat: %v", err)
	}
	clock = start.Add(41 * time.Second)
	if r := refusal(); r != nil {
		t.Fatalf("refusal after being served = %+v, want none: a new run started now", *r)
	}
}

// TestPruneInstanceRefusals pins that the sweep drops a process's run of
// refusals once it has asked nothing for heartbeat_timeout (the process is
// gone or was served elsewhere), and keeps a recent one.
func TestPruneInstanceRefusals(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.cfg.WorkerTimeout = 30 * time.Second
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	old := instanceRefusalKey{"w1", "gone"}
	recent := instanceRefusalKey{"w1", "asking"}
	s.instanceRefusals.Store(old, &instanceRefusal{firstAt: now.Add(-time.Hour), lastAt: now.Add(-31 * time.Second)})
	s.instanceRefusals.Store(recent, &instanceRefusal{firstAt: now.Add(-time.Hour), lastAt: now.Add(-time.Second)})

	s.pruneInstanceRefusals(t.Context())

	if _, ok := s.instanceRefusals.Load(old); ok {
		t.Fatal("a run idle for longer than heartbeat_timeout was kept")
	}
	if _, ok := s.instanceRefusals.Load(recent); !ok {
		t.Fatal("a recent run was pruned")
	}
}

// TestParkedLeaseOfAWorkerTakenOfflineMeanwhileGetsNoWork pins that a request
// that parked while its worker was online, and is woken after the worker went
// offline (a graceful deregister, or the heartbeat sweep), gets no work. Its
// process has usually gone, so a task leased to it would wait in a dead inbox
// until the stale-assignment reaper took it back. Only the retry after a park
// checks this: a request that arrives from an offline worker is still served
// (see the known gaps in docs/architecture.md), so a live worker the sweep
// wrongly took offline is refused once at most, not starved.
func TestParkedLeaseOfAWorkerTakenOfflineMeanwhileGetsNoWork(t *testing.T) {
	st := newCheckedFake(t)
	s := newMetricsScheduler(st, &recordBus{}, "f1")
	s.ctx = t.Context()
	s.leaseHoldTimeout = 30 * time.Second
	one := 1
	w, ids := seedLeaseFixture(t, st, []*int{&one})

	// The worker takes the one ready task, so its next request parks.
	if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 1 {
		t.Fatalf("first lease = %v, want the one task", got)
	}
	req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
	if err != nil {
		t.Fatalf("marshal lease request: %v", err)
	}
	done := make(chan []byte, 1)
	go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		parked := parkedOn(s.waiters, "q1")
		if parked > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second lease request never parked")
		}
		time.Sleep(time.Millisecond)
	}

	// While it is parked the worker deregisters, which returns its task to
	// ready, and a broadcast wakes the parked request.
	reclaimed, offlined, err := st.OfflineWorker(t.Context(), w.ID, "", time.Now().UTC())
	if err != nil || !offlined || len(reclaimed) != 1 {
		t.Fatalf("OfflineWorker = (%d reclaimed, %v, %v), want (1, true, nil)", len(reclaimed), offlined, err)
	}
	s.waiters.notifyAll()

	select {
	case raw := <-done:
		var rep protocol.LeaseReply
		if err := json.Unmarshal(raw, &rep); err != nil {
			t.Fatalf("unmarshal lease reply: %v", err)
		}
		if len(rep.Assignments) != 0 {
			t.Fatalf("woken lease of an offline worker = %s, want no assignments", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the parked lease request never returned")
	}
	if task := mustTaskOf(t, st, ids[0]); task.Status != store.TaskStatusReady {
		t.Fatalf("task = %q, want ready (not leased to the offline worker)", task.Status)
	}
}

// TestParkedLeaseOfAWorkerTakenOfflineWhileLeasingGetsNoWork covers the window
// the test above does not: a request woken while its worker is still online
// reads it online, and the worker then goes offline (a deregister) or is
// deleted (an ephemeral member removed) before the lease commits. That is the
// order a preempted worker produces: its own shutdown reports return its tasks
// to ready, waking its parked request, just before its deregister lands. The
// lease must not commit, or the task waits in a dead inbox for the
// stale-assignment reaper and a deleted worker's row is not even there.
func TestParkedLeaseOfAWorkerTakenOfflineWhileLeasingGetsNoWork(t *testing.T) {
	for _, gone := range []bool{false, true} {
		for name, st := range raceBackends(t) {
			label := "offline/" + name
			if gone {
				label = "deleted/" + name
			}
			t.Run(label, func(t *testing.T) {
				wrapped := &racingLeaseStore{Store: st}
				s := newMetricsScheduler(wrapped, &recordBus{}, "f1")
				s.ctx = t.Context()
				s.leaseHoldTimeout = 30 * time.Second
				one := 1
				w, ids := seedLeaseFixture(t, st, []*int{&one})

				// The worker takes the one ready task, so its next request parks.
				if got, _ := leaseAs(t, s, w.ID, ""); len(got) != 1 {
					t.Fatalf("first lease = %v, want the one task", got)
				}
				// The deregister lands after the woken request has read the worker
				// online and chosen a task, just before its lease commits.
				wrapped.hook = &once{fn: func() {
					if _, offlined, err := st.OfflineWorker(context.Background(), w.ID, "", time.Now().UTC()); err != nil || !offlined {
						t.Errorf("OfflineWorker = (%v, %v), want (true, nil)", offlined, err)
					}
					if gone {
						if err := st.DeleteWorkerIfRemovable(context.Background(), w.ID); err != nil {
							t.Errorf("DeleteWorkerIfRemovable: %v", err)
						}
					}
				}}
				req, err := json.Marshal(protocol.LeaseRequest{WorkerID: w.ID})
				if err != nil {
					t.Fatalf("marshal lease request: %v", err)
				}
				done := make(chan []byte, 1)
				go func() { done <- s.handleLeaseRequest(w.ID, "q1", req) }()
				deadline := time.Now().Add(5 * time.Second)
				for {
					parked := parkedOn(s.waiters, "q1")
					if parked > 0 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the second lease request never parked")
					}
					time.Sleep(time.Millisecond)
				}

				// A new task becomes ready and wakes the parked request.
				held := mustTaskOf(t, st, ids[0])
				heldJob, heldStep := mustJob(t, st, held.JobID), mustStep(t, st, held.StepID)
				heldJob.ID, heldStep.ID = uuid.NewString(), uuid.NewString()
				heldStep.JobID = heldJob.ID
				fresh := store.Task{
					ID: uuid.NewString(), JobID: heldJob.ID, StepID: heldStep.ID,
					Name: "t", Status: store.TaskStatusReady, Parameters: map[string]string{},
					RequiredCores: &one,
				}
				storetest.Submit(t, st, store.JobSubmission{Job: heldJob, Steps: []store.Step{heldStep}, Tasks: []store.Task{fresh}})
				s.waiters.notifyAll()

				// The woken walk leases nothing and the request parks again for
				// the rest of its hold; the next wake reads the worker gone and
				// answers it.
				waitParked(t, s.waiters, 1)
				s.waiters.notifyAll()

				select {
				case raw := <-done:
					var rep protocol.LeaseReply
					if err := json.Unmarshal(raw, &rep); err != nil {
						t.Fatalf("unmarshal lease reply: %v", err)
					}
					if len(rep.Assignments) != 0 {
						t.Fatalf("lease committed for a worker taken offline meanwhile: %s, want no assignments", raw)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the parked lease request never returned")
				}
				for _, id := range []string{ids[0], fresh.ID} {
					if task := mustTaskOf(t, st, id); task.Status != store.TaskStatusReady || task.AssignedWorkerID != "" {
						t.Errorf("task %s = %q on %q, want ready and unassigned", id, task.Status, task.AssignedWorkerID)
					}
				}
				if attempts, err := st.ListTaskAttempts(t.Context(), fresh.ID); err != nil || len(attempts) != 0 {
					t.Errorf("attempts of the new task = (%+v, %v), want none", attempts, err)
				}
			})
		}
	}
}

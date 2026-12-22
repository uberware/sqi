// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

const mib = int64(1) << 20

// reportPeak sends task t1's current attempt a report of status carrying peak,
// from the worker named by subject ("" for the attempt's own).
func reportPeak(t *testing.T, h *failureHarness, status, subject string, peak *int64) {
	t.Helper()
	attempt := h.current["t1"]
	if subject == "" {
		subject = attempt.WorkerID
	}
	exit := 0
	msg := protocol.TaskStatusMsg{
		Version: protocol.ProtocolVersion, TaskID: "t1", AttemptID: attempt.ID,
		Status: status, ExitCode: &exit, PeakMemoryBytes: peak, At: time.Now().UTC(),
	}
	if status == "failed" {
		msg.HandBack = protocol.MessageWorkerShutdown
	}
	if err := h.s.processTaskStatus(t.Context(), subject, msg, time.Now().UTC(), time.Now().UTC()); err != nil {
		t.Fatalf("processTaskStatus(%s): %v", status, err)
	}
}

func (h *failureHarness) attemptPeak(t *testing.T) *int64 {
	t.Helper()
	a, err := h.st.GetTaskAttempt(t.Context(), h.current["t1"].ID)
	if err != nil {
		t.Fatalf("GetTaskAttempt: %v", err)
	}
	return a.PeakMemoryBytes
}

func newPeakHarness(t *testing.T) *failureHarness {
	t.Helper()
	h := newFailureHarness(t, RetryPolicy{MaxAttempts: 2})
	h.seedRunningTask("j1", "t1", "w1")
	return h
}

func TestTaskStatus_TerminalReportRecordsPeak(t *testing.T) {
	for _, status := range []string{"succeeded", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			h := newPeakHarness(t)
			peak := 700 * mib
			reportPeak(t, h, status, "", &peak)
			if got := h.attemptPeak(t); got == nil || *got != peak {
				t.Errorf("attempt peak = %v, want %d", got, peak)
			}
			j, err := h.st.GetJob(t.Context(), "j1")
			if err != nil {
				t.Fatalf("GetJob: %v", err)
			}
			if j.PeakMemoryBytes == nil || *j.PeakMemoryBytes != peak || j.PeakMemoryTaskID != "t1" {
				t.Errorf("job peak = (%v, %q), want (%d, t1)", j.PeakMemoryBytes, j.PeakMemoryTaskID, peak)
			}
		})
	}
}

func TestTaskStatus_RunningReportPeakIgnored(t *testing.T) {
	h := newPeakHarness(t)
	peak := 700 * mib
	reportPeak(t, h, "running", "", &peak)
	if got := h.attemptPeak(t); got != nil {
		t.Errorf("attempt peak = %d after a running report, want none", *got)
	}
}

func TestTaskStatus_PeakFromAnotherWorkerIgnored(t *testing.T) {
	h := newPeakHarness(t)
	peak := 700 * mib
	reportPeak(t, h, "succeeded", "w-forged", &peak)
	if got := h.attemptPeak(t); got != nil {
		t.Errorf("attempt peak = %d from a worker not holding the task, want none", *got)
	}
}

func TestTaskStatus_NegativePeakIgnoredNotRetried(t *testing.T) {
	h := newPeakHarness(t)
	peak := int64(-5)
	reportPeak(t, h, "succeeded", "", &peak) // fails the test if it returns an error (a Nak)
	if got := h.attemptPeak(t); got != nil {
		t.Errorf("attempt peak = %d, want none", *got)
	}
	if got := h.taskStatus("t1"); got != "succeeded" {
		t.Errorf("task status = %s, want succeeded: the report still applies", got)
	}
}

func TestTaskStatus_CanceledReportRecordsPeak(t *testing.T) {
	h := newPeakHarness(t)
	if _, ok, err := h.st.CancelTaskExecution(t.Context(), "t1", "canceled by a user", time.Now().UTC()); err != nil || !ok {
		t.Fatalf("CancelTaskExecution = (%v, %v)", ok, err)
	}
	peak := 900 * mib
	reportPeak(t, h, "canceled", "", &peak) // the worker's report arrives after the server closed the attempt
	if got := h.attemptPeak(t); got == nil || *got != peak {
		t.Errorf("attempt peak = %v, want %d", got, peak)
	}
	j, err := h.st.GetJob(t.Context(), "j1")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if j.PeakMemoryBytes == nil || *j.PeakMemoryBytes != peak || j.PeakMemoryTaskID != "t1" {
		t.Errorf("job peak = (%v, %q), want (%d, t1)", j.PeakMemoryBytes, j.PeakMemoryTaskID, peak)
	}
}

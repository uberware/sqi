// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import "github.com/uberware/sqi/internal/worker/status"

// terminalReport is the terminal status of an attempt that ended with st,
// having used at most peak bytes of memory.
func terminalReport(st string, exitCode *int, reason string, cause error, lp *int, peak *int64) status.TerminalReport {
	return status.TerminalReport{
		Status:          st,
		ExitCode:        exitCode,
		FailureReason:   reason,
		Fault:           faultOf(cause),
		Stalled:         stalledOf(cause),
		LastProgress:    lp,
		PeakMemoryBytes: peak,
	}
}

// closeMeter closes the run's meter, once its environments have exited, and
// returns the attempt's peak memory in bytes, or nil when none was measured or
// there is no run (an assignment refused before it started).
func (r *taskRun) closeMeter() *int64 {
	if r == nil {
		return nil
	}
	peak, ok := r.meter.Close()
	if !ok {
		return nil
	}
	return &peak
}

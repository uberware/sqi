// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import (
	"net/http"
	"time"
)

const (
	// LogPollInterval is how often SettleLogs re-reads a job's log.
	LogPollInterval = 250 * time.Millisecond
	// LogQuiet is how long a job's log must stay unchanged before it counts
	// as fully stored: status and logs reach the server through separate
	// consumers, so a job can be terminal before its last chunk is stored.
	LogQuiet = 2 * time.Second
	// LogMinAfterTerminal is the least time SettleLogs waits after the job
	// went terminal, unless every expected line is already present.
	LogMinAfterTerminal = 3 * time.Second
	// LogMaxWait caps the wait for a log that keeps changing.
	LogMaxWait = 20 * time.Second
)

// SettleLogs reads a finished job's log until it is complete enough to score.
// It returns at once when complete reports the log has every expected line
// (see [JobFixture.OutputComplete]); otherwise it returns once the log has
// been unchanged for LogQuiet and at least LogMinAfterTerminal has passed
// since terminalAt, or at LogMaxWait after terminalAt with the last read. now
// and sleep are injected so the rule can be tested without waiting.
func SettleLogs(read func() string, terminalAt time.Time, complete func(string) bool, now func() time.Time, sleep func(time.Duration)) string {
	last := read()
	lastChange := now()
	for {
		if complete(last) {
			return last
		}
		t := now()
		if t.Sub(lastChange) >= LogQuiet && t.Sub(terminalAt) >= LogMinAfterTerminal {
			return last
		}
		if t.Sub(terminalAt) >= LogMaxWait {
			return last
		}
		sleep(LogPollInterval)
		if cur := read(); cur != last {
			last, lastChange = cur, now()
		}
	}
}

// IsTemplateRefusal reports whether a job-submission status means the server
// refused the template or its parameters. Only 422 does: every other 4xx is
// about the request a harness built (a missing farm, a URL too long), and
// counting it would pass an .invalid fixture for a reason that is not sqi's.
func IsTemplateRefusal(code int) bool {
	return code == http.StatusUnprocessableEntity
}

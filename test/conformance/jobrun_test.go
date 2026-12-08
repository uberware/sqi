// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/uberware/sqi/test/conformance"
)

// fakeClock is a clock whose sleep advances it, so SettleLogs runs instantly.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time                  { return c.now }
func (c *fakeClock) Sleep(d time.Duration)           { c.now = c.now.Add(d) }
func (c *fakeClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

func TestSettleLogs_WaitsForQuietAfterTerminal(t *testing.T) {
	t.Run("returns at once when every expected line is present", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		reads := 0
		got := conformance.SettleLogs(func() string { reads++; return "ALL" }, terminal,
			func(s string) bool { return s == "ALL" }, clk.Now, clk.Sleep)
		if got != "ALL" || reads != 1 || clk.Since(terminal) != 0 {
			t.Fatalf("got %q after %d reads and %s; want ALL after one read at once", got, reads, clk.Since(terminal))
		}
	})
	t.Run("waits for quiet and the minimum after terminal", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		logs := []string{"a", "ab", "abc"}
		reads := 0
		read := func() string {
			reads++
			if reads <= len(logs) {
				return logs[reads-1]
			}
			return "abc"
		}
		got := conformance.SettleLogs(read, terminal, func(string) bool { return false }, clk.Now, clk.Sleep)
		if got != "abc" {
			t.Fatalf("got %q, want the settled log %q", got, "abc")
		}
		waited := clk.Since(terminal)
		if waited < conformance.LogMinAfterTerminal {
			t.Errorf("returned %s after terminal, want at least %s", waited, conformance.LogMinAfterTerminal)
		}
		// The last change was the third read; quiet must have lasted conformance.LogQuiet.
		lastChange := terminal.Add(2 * conformance.LogPollInterval)
		if quiet := clk.now.Sub(lastChange); quiet < conformance.LogQuiet {
			t.Errorf("returned after %s of quiet, want at least %s", quiet, conformance.LogQuiet)
		}
		if waited >= conformance.LogMaxWait {
			t.Errorf("returned at the %s cap; want it to settle earlier", conformance.LogMaxWait)
		}
	})
	t.Run("gives up at the cap", func(t *testing.T) {
		clk := &fakeClock{now: time.Unix(1000, 0)}
		terminal := clk.now
		n := 0
		read := func() string { n++; return string(rune('a' + n%26)) }
		got := conformance.SettleLogs(read, terminal, func(string) bool { return false }, clk.Now, clk.Sleep)
		if waited := clk.Since(terminal); waited < conformance.LogMaxWait || waited > conformance.LogMaxWait+conformance.LogPollInterval {
			t.Errorf("returned after %s, want the %s cap", waited, conformance.LogMaxWait)
		}
		if got == "" {
			t.Error("want the last read returned")
		}
	})
}

func TestIsTemplateRefusal_OnlyUnprocessableEntity(t *testing.T) {
	tests := []struct {
		code int
		want bool
	}{
		{http.StatusUnprocessableEntity, true},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusNotFound, false},
		{http.StatusRequestEntityTooLarge, false},
		{http.StatusRequestURITooLong, false},
		{http.StatusTooManyRequests, false},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			if got := conformance.IsTemplateRefusal(tc.code); got != tc.want {
				t.Errorf("IsTemplateRefusal(%d) = %v, want %v", tc.code, got, tc.want)
			}
		})
	}
}

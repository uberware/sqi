// SPDX-License-Identifier: AGPL-3.0-or-later

package report

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/loadtest/measure"
	"github.com/uberware/sqi/internal/loadtest/scenario"
)

// Finding severities. An "error" is something that makes the run's result
// unreliable or points at a defect in sqi: dropped pushes, a throttled
// generator, workers lost without cause, or a leak large enough to end in an
// out-of-memory kill. A "warn" is something to look at that does not on its
// own invalidate the run. Neither changes the run's exit status, which only
// invariants, validity and completeness decide.
const (
	SeverityWarn  = "warn"
	SeverityError = "error"
)

// Finding rule names.
const (
	RuleGoroutineGrowth      = "goroutine-growth"
	RuleRSSGrowth            = "rss-growth"
	RuleWALCheckpointsBehind = "wal-checkpoints-behind"
	RuleWSDrops              = "ws-drops"
	RuleRateLimited          = "rate-limited"
	RuleStreamAtCap          = "stream-at-cap"
	RuleWorkersOffline       = "workers-offline-under-load"
	RuleRejected             = "submissions-rejected"
	RuleFellBehind           = "server-fell-behind"

	// The runner's own rules, which read what only a live run knows (the
	// fleet's churn, the --allow-saturated flag) and so cannot be recomputed
	// from a record: Merge carries them over from the shards.
	RuleChurnFailed        = "churn-failed"
	RuleGeneratorSaturated = "generator-saturated"
)

// runnerRules are the rules Merge carries over from the shards' findings.
var runnerRules = map[string]bool{RuleChurnFailed: true, RuleGeneratorSaturated: true}

const (
	// minTrendPoints is the fewest post-warmup samples a growth rule needs
	// before it trusts a fitted slope.
	minTrendPoints = 10
	// minTrendSpan is the shortest steady-state span a growth rule projects
	// from: a few minutes of a server warming its caches looks like a leak
	// when projected over a week.
	minTrendSpan = 30 * time.Minute
	// goroutineR2 is the r² a goroutine trend must exceed to be flagged.
	goroutineR2 = 0.8
	// rssR2 is the r² an RSS trend must reach to be projected. RSS is noisier
	// than a goroutine count, so the bar is lower, but a flat series with a
	// few spikes must not be projected a week out.
	rssR2 = 0.5
	// rssProjectionHours is the 7 days the RSS slope is projected over.
	rssProjectionHours = 7 * 24
	// rssBudgetBytes is the projected 7-day RSS growth that is flagged.
	rssBudgetBytes = 1 << 30
	// walBehindStreak is the run of partial WAL checkpoints in a row that is
	// flagged: one or two mean a reader was mid-snapshot, and the next
	// checkpoint takes what they left.
	walBehindStreak = 3
	// capFraction is the share of its byte cap at which a stream is "at cap".
	capFraction = 0.95
	// rejectedErrorPct is the share of submission attempts, in percent, above
	// which rejected submissions are an error rather than a warning.
	rejectedErrorPct = 1.0
	// maxDrainFraction is the share of the scenario's duration a drain may
	// take before the server is said to have fallen behind.
	maxDrainFraction = 0.25
)

// streamLogs is the JetStream stream of task logs, which holds the chunks
// the server has not stored yet.
const streamLogs = bus.StreamLogs

// Findings applies the rules to a record. steadyFrom is the end of warmup:
// the growth and worker-count rules look only at samples at or after it.
// Findings come back in a fixed rule order.
func Findings(r *Record, steadyFrom time.Time) []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, rule := range []func(*Record, time.Time) *Finding{
		goroutineGrowth, rssGrowth, walCheckpointsBehind, wsDrops, rateLimited, submissionsRejected, streamAtCap, workersOffline, fellBehind,
	} {
		if f := rule(r, steadyFrom); f != nil {
			out = append(out, *f)
		}
	}
	return out
}

// findSeries returns the named series cut to the run (see Record.inRun), or
// nil.
func findSeries(r *Record, name string) *measure.Series {
	for i := range r.Series {
		if r.Series[i].Name == name {
			s := r.inRun(r.Series[i])
			return &s
		}
	}
	return nil
}

// trendSpan is how long the series' points at or after from cover.
func trendSpan(s *measure.Series, from time.Time) time.Duration {
	var first, last time.Time
	for _, p := range s.Points {
		if p.T.Before(from) {
			continue
		}
		if first.IsZero() {
			first = p.T
		}
		last = p.T
	}
	return last.Sub(first)
}

// trendReady reports whether s has enough steady-state data for a growth
// rule: minTrendPoints samples spanning at least minTrendSpan.
func trendReady(s *measure.Series, from time.Time) bool {
	return s != nil && pointsFrom(s, from) >= minTrendPoints && trendSpan(s, from) >= minTrendSpan
}

// pointsFrom counts the points at or after from.
func pointsFrom(s *measure.Series, from time.Time) int {
	n := 0
	for _, p := range s.Points {
		if !p.T.Before(from) {
			n++
		}
	}
	return n
}

func goroutineGrowth(r *Record, from time.Time) *Finding {
	s := findSeries(r, "server.goroutines")
	if !trendReady(s, from) {
		return nil
	}
	slope, r2 := measure.Slope(s.Points, from)
	if slope <= 0 || r2 <= goroutineR2 {
		return nil
	}
	return &Finding{
		Rule: RuleGoroutineGrowth, Severity: SeverityWarn,
		Message: fmt.Sprintf("server goroutines grew steadily after warmup: +%.1f/h (r²=%.2f); a leak shows as growth that does not level off", slope, r2),
	}
}

func rssGrowth(r *Record, from time.Time) *Finding {
	s := findSeries(r, "server.rss_bytes")
	if !trendReady(s, from) {
		return nil
	}
	slope, r2 := measure.Slope(s.Points, from)
	projected := slope * rssProjectionHours
	if r2 < rssR2 || projected <= rssBudgetBytes {
		return nil
	}
	return &Finding{
		Rule: RuleRSSGrowth, Severity: SeverityWarn,
		Message: fmt.Sprintf("server RSS grew %s/h after warmup (r²=%.2f), projecting %s over 7 days (budget %s)",
			fmtBytes(slope), r2, fmtBytes(projected), fmtBytes(rssBudgetBytes)),
	}
}

// walCheckpointsBehind flags a SQLite server whose periodic WAL checkpoints
// left pages behind several times in a row while the WAL kept growing:
// readers held snapshots long enough that checkpoints did not catch up, so
// the WAL carried pages not yet in the database. It reads the server's
// checkpoint metrics, not the WAL file's size: SQLite never shrinks that file
// after a checkpoint (it reuses it from the start), so a file that only grows
// says nothing about whether checkpoints keep up.
func walCheckpointsBehind(r *Record, _ time.Time) *Finding {
	streak := findSeries(r, "store.wal_checkpoint_partial_streak")
	if streak == nil {
		return nil
	}
	remaining := findSeries(r, "store.wal_checkpoint_remaining_pages")
	longest, behind := longestBehindRun(streak, findSeries(r, "store.wal_checkpoint_pages"), remaining)
	if longest < walBehindStreak {
		return nil
	}
	pages := ""
	if remaining != nil {
		pages = fmt.Sprintf(" (up to %.0f pages left behind)", behind)
	}
	return &Finding{
		Rule: RuleWALCheckpointsBehind, Severity: SeverityWarn,
		Message: fmt.Sprintf("%.0f periodic WAL checkpoints in a row could not move every page into the database%s: "+
			"readers held snapshots long enough that checkpoints did not catch up", longest, pages),
	}
}

// longestBehindRun walks the partial-streak series and returns the longest
// run of partial checkpoints over one WAL, and the most pages any run of at
// least walBehindStreak left behind.
//
// The streak alone over-counts: between two periodic checkpoints, the write
// connection's automatic checkpoint can catch up and SQLite restart the WAL
// from its start. The WAL's page count only grows until it restarts, so a
// partial checkpoint that saw fewer pages than the one before starts a new
// run. Without the pages series, the streak is taken as it is.
func longestBehindRun(streak, pages, remaining *measure.Series) (longest, behind float64) {
	pagesAt, remainingAt := valuesByTime(pages), valuesByTime(remaining)
	var run, runBehind, prev, prevPages float64
	havePrevPages := false
	for _, p := range streak.Points {
		pg, hasPages := pagesAt[p.T.UnixNano()]
		switch {
		case p.V < prev: // a complete checkpoint ended the run
			run, runBehind = p.V, 0
		case p.V > prev && hasPages && havePrevPages && pg < prevPages: // the WAL restarted
			run, runBehind = 1, 0
		case p.V > prev:
			run += p.V - prev
		}
		prev = p.V
		if hasPages {
			prevPages, havePrevPages = pg, true
		}
		if run > 0 {
			runBehind = max(runBehind, remainingAt[p.T.UnixNano()])
		}
		if run >= walBehindStreak {
			longest, behind = max(longest, run), max(behind, runBehind)
		}
	}
	return longest, behind
}

// valuesByTime indexes a series' values by their sample time, in Unix
// nanoseconds. Series scraped together share their sample times.
func valuesByTime(s *measure.Series) map[int64]float64 {
	if s == nil {
		return nil
	}
	m := make(map[int64]float64, len(s.Points))
	for _, p := range s.Points {
		m[p.T.UnixNano()] = p.V
	}
	return m
}

func wsDrops(r *Record, _ time.Time) *Finding {
	n := r.Counters[CounterWSDrops]
	if n <= 0 {
		return nil
	}
	return &Finding{
		Rule: RuleWSDrops, Severity: SeverityError,
		Message: fmt.Sprintf("WebSocket clients missed %d pushes (sequence gaps)", n),
	}
}

func rateLimited(r *Record, _ time.Time) *Finding {
	n := r.Counters[CounterSubmitStatusPrefix+"429"]
	if n <= 0 {
		return nil
	}
	return &Finding{
		Rule: RuleRateLimited, Severity: SeverityError,
		Message: fmt.Sprintf("%d submissions were answered 429: the server's rate limiter throttled the run; set http.rate_limit.enabled: false or use more source addresses", n),
	}
}

// submissionsRejected flags submissions the server did not accept: answered
// with a status outside 2xx, or not answered at all (status 0). A 2xx whose
// body could not be read is not counted: the server took the job.
func submissionsRejected(r *Record, _ time.Time) *Finding {
	var attempts, rejected int64
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(r.Counters)) {
		code, ok := strings.CutPrefix(k, CounterSubmitStatusPrefix)
		n := r.Counters[k]
		if !ok || n <= 0 {
			continue
		}
		attempts += n
		if strings.HasPrefix(code, "2") || strings.HasPrefix(code, "-") {
			continue
		}
		rejected += n
		label := code
		if code == "0" {
			label = "0 (no answer)"
		}
		parts = append(parts, fmt.Sprintf("%s x%d", label, n))
	}
	if rejected == 0 {
		return nil
	}
	pct := float64(rejected) * 100 / float64(attempts)
	sev := SeverityWarn
	if pct > rejectedErrorPct {
		sev = SeverityError
	}
	return &Finding{
		Rule: RuleRejected, Severity: sev,
		Message: fmt.Sprintf("%d of %d submissions (%.1f%%) were not accepted: %s; their jobs are not in the run, so it measured less load than the scenario offers",
			rejected, attempts, pct, strings.Join(parts, ", ")),
	}
}

// fellBehind flags a server that did not keep up with the load offered: its
// jobs took more than a quarter of the run's duration to drain after
// submissions stopped, or it held more open tasks when they stopped than it
// had finished in the last tenth of the window. Either way its latencies and
// growth slopes describe a backlog rather than the scenario's steady state.
func fellBehind(r *Record, _ time.Time) *Finding {
	var why []string
	if r.Scenario != nil && r.Scenario.Duration.Duration > 0 {
		dur := r.Scenario.Duration.Duration
		if d := r.Drain(); d > time.Duration(maxDrainFraction*float64(dur)) {
			why = append(why, fmt.Sprintf("its jobs took %s to drain after submissions stopped, more than %.0f%% of the %s duration",
				fmtDur(d.Round(time.Second)), maxDrainFraction*100, fmtDur(dur)))
		}
	}
	if b := r.Backlog; b != nil && b.Open > b.TailCompleted {
		why = append(why, fmt.Sprintf("%d tasks were still open when submissions stopped, more than the %d it finished in the window's last %s",
			b.Open, b.TailCompleted, fmtDur(r.MeasuredEnd().Sub(b.TailFrom).Round(time.Second))))
	}
	if len(why) == 0 {
		return nil
	}
	return &Finding{
		Rule: RuleFellBehind, Severity: SeverityWarn,
		Message: "the server fell behind the offered load: " + strings.Join(why, "; ") + "; its numbers describe a backlog, so size the scenario down or the server up",
	}
}

// NoneAccepted reports whether the run's scenario submits jobs but the server
// accepted none of them. Every invariant holds vacuously on such a run, so it
// says nothing about the server: a key without jobs.write, a template the
// server refuses, or every submission throttled.
func (r *Record) NoneAccepted() bool {
	return r.Scenario != nil && len(r.Scenario.Jobs) > 0 && r.Counters[CounterJobsSubmitted] == 0
}

// streamAtCap reports SQI_LOGS reaching its byte cap, as the broker reported
// it while the run was sampled (js.max_bytes). A run that recorded no cap (a
// stream with none, or a run whose observer could not read JetStream) gets no
// finding.
func streamAtCap(r *Record, _ time.Time) *Finding {
	s := findSeries(r, "js.bytes{"+streamLogs+"}")
	limit := findSeries(r, "js.max_bytes{"+streamLogs+"}")
	if s == nil || len(s.Points) == 0 || limit == nil || len(limit.Points) == 0 {
		return nil
	}
	capBytes := limit.Points[len(limit.Points)-1].V
	peak := 0.0
	for _, p := range s.Points {
		peak = math.Max(peak, p.V)
	}
	if capBytes <= 0 || peak < capFraction*capBytes {
		return nil
	}
	return &Finding{
		Rule: RuleStreamAtCap, Severity: SeverityWarn,
		Message: fmt.Sprintf("stream %s reached %s of its %s cap: the server is not storing log chunks as fast as workers send them, and the broker drops the oldest unstored chunks from here on",
			streamLogs, fmtBytes(peak), fmtBytes(capBytes)),
	}
}

// hasChurn reports whether any worker group crashes or disconnects.
func hasChurn(sc *scenario.Scenario) bool {
	for _, g := range sc.Workers {
		if g.Churn.CrashPerHour != 0 || g.Churn.DisconnectPerHour != 0 {
			return true
		}
	}
	return false
}

func workersOffline(r *Record, from time.Time) *Finding {
	live := r.Counters[CounterWorkersLive]
	s := findSeries(r, "workers.online")
	if r.Scenario == nil || hasChurn(r.Scenario) || live <= 0 || s == nil {
		return nil
	}
	lowest, below := math.Inf(1), 0
	for _, p := range s.Points {
		// Past Ended the fleet is being stopped: the run's last sample is
		// taken after its workers have gone.
		if p.T.Before(from) || (!r.Ended.IsZero() && p.T.After(r.Ended)) {
			continue
		}
		lowest = math.Min(lowest, p.V)
		if p.V < float64(live) {
			below++
		}
	}
	if below == 0 {
		return nil
	}
	return &Finding{
		Rule: RuleWorkersOffline, Severity: SeverityError,
		Message: fmt.Sprintf("workers.online fell below the %d live workers in %d samples between warmup and the end of the run (lowest %.0f) although no churn ran",
			live, below, lowest),
	}
}

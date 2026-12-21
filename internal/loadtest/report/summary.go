// SPDX-License-Identifier: AGPL-3.0-or-later

package report

import (
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uberware/sqi/internal/loadtest/measure"
)

// gaugeCounters are counters that hold a level, not a count of events, so a
// per-second rate of them means nothing.
var gaugeCounters = map[string]bool{CounterWorkersLive: true}

// growthSeries are the series whose slope the Growth section reports, as exact
// names or, ending in "{", as the prefix of a labeled family.
var growthSeries = []string{
	"server.rss_bytes", "server.goroutines", "server.open_fds",
	"disk.sqlite_db_bytes", "disk.sqlite_wal_bytes", "disk.nats_bytes", "pg.db_bytes",
	"js.bytes{",
}

// resourceSeries are the series the Server resources section reports, in the
// same notation as growthSeries.
var resourceSeries = []string{
	"server.", "disk.", "pg.", "js.bytes{", "http.p95_s{",
	"workers.online", "sched.idle_workers", "sched.queue_depth{",
	"store.wal_checkpoint_partial_streak", "store.wal_checkpoint_remaining_pages",
}

func matchesAny(name string, patterns []string) bool {
	for _, p := range patterns {
		if name == p || (strings.HasSuffix(p, "{") || strings.HasSuffix(p, ".")) && strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// writeSummary renders the record as summary.md.
func writeSummary(w io.Writer, r *Record) error {
	var b strings.Builder
	summaryHeader(&b, r)
	summaryValidity(&b, r)
	summaryThroughput(&b, r)
	summaryLeaseWalks(&b, r)
	summaryLatency(&b, r)
	summarySlowFirstLeases(&b, r)
	summaryResources(&b, r)
	summaryGrowth(&b, r)
	summaryFaults(&b, r)
	summaryRework(&b, r)
	summaryReclaims(&b, r)
	summaryInvariants(&b, r)
	summaryFindings(&b, r)
	summaryUnavailable(&b, r)
	_, err := io.WriteString(w, b.String())
	return err
}

func summaryHeader(b *strings.Builder, r *Record) {
	fmt.Fprintf(b, "# sqi-load run %s\n\n", r.RunID)
	name := "(none)"
	if r.Scenario != nil && r.Scenario.Name != "" {
		name = r.Scenario.Name
	}
	fmt.Fprintf(b, "- Scenario: %s (%s)\n", name, r.Mode)
	if r.Shard != "" {
		fmt.Fprintf(b, "- Shard: %s\n", r.Shard)
	}
	fmt.Fprintf(b, "- Run: %s to %s (%s); warmup %s\n",
		r.Started.UTC().Format(time.RFC3339), r.Ended.UTC().Format(time.RFC3339),
		fmtDur(r.Ended.Sub(r.Started)), fmtDur(r.warmup()))
	if !r.WindowEnd.IsZero() {
		fmt.Fprintf(b, "- Submissions stopped: %s (%s in); drain %s\n",
			r.WindowEnd.UTC().Format(time.RFC3339), fmtDur(r.WindowEnd.Sub(r.Started)), fmtDur(r.Drain()))
	}
	fmt.Fprintf(b, "- Environment: %s/%s, %d CPUs, sqi %s (%s), store %s\n",
		r.Env.OS, r.Env.Arch, r.Env.CPUs, orDash(r.Env.SQIVersion), orDash(r.Env.Commit), orDash(r.Env.Store))
	if len(r.Env.Flags) > 0 {
		fmt.Fprintf(b, "- Flags: %s\n", strings.Join(r.Env.Flags, " "))
	}
	b.WriteString("\n")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func seriesPeak(s *measure.Series) (peak float64, ok bool) {
	if s == nil || len(s.Points) == 0 {
		return 0, false
	}
	peak = math.Inf(-1)
	for _, p := range s.Points {
		peak = math.Max(peak, p.V)
	}
	return peak, true
}

func summaryValidity(b *strings.Builder, r *Record) {
	b.WriteString("## Validity\n\n")
	if r.Valid {
		b.WriteString("- VALID: the load generator kept up.\n")
	} else {
		fmt.Fprintf(b, "- INVALID: %s\n", orDash(r.InvalidReason))
		b.WriteString("  The numbers below describe a saturated or failed generator, not the server.\n")
	}
	if !r.Complete {
		b.WriteString("- INCOMPLETE: the run ended before its planned duration.\n")
	}
	var gen []string
	if v, ok := seriesPeak(findSeries(r, "gen.cpu_cores")); ok {
		gen = append(gen, fmt.Sprintf("peak CPU %.2f cores of %d", v, r.Env.CPUs))
	}
	if v, ok := seriesPeak(findSeries(r, "gen.sched_lag_p99_s")); ok {
		gen = append(gen, "peak p99 schedule lag "+fmtDur(secondsToDuration(v)))
	}
	if len(gen) > 0 {
		fmt.Fprintf(b, "- Generator: %s.\n", strings.Join(gen, ", "))
	}
	b.WriteString("\n")
}

func summaryThroughput(b *strings.Builder, r *Record) {
	steady := r.hasSteadyBasis()
	b.WriteString("## Throughput\n\n")
	if steady {
		fmt.Fprintf(b, "Rates are steady-window rates: each counter's growth from the end of warmup to the end of submissions, divided by that window (%s). ", fmtDur(r.steadyWindow()))
	} else {
		fmt.Fprintf(b, "Rates are run averages: each counter's count from the start to the end of submissions (%s), warmup included, because no counters were snapshotted at the end of warmup. ", fmtDur(r.MeasuredEnd().Sub(r.Started)))
	}
	b.WriteString("Total is the count at the end of the run, drain included; In window is the part the rate is taken over.\n\n")
	if len(r.Counters) == 0 {
		b.WriteString("No counters were recorded.\n\n")
		return
	}
	b.WriteString("| Counter | Total | In window | Per second |\n|---|---:|---:|---:|\n")
	for _, k := range slices.Sorted(maps.Keys(r.Counters)) {
		in, rate := "-", "-"
		if v, ok := r.rate(k, steady); ok && !gaugeCounters[k] {
			in, rate = strconv.FormatInt(r.inWindow(k, steady), 10), strconv.FormatFloat(v, 'f', 2, 64)
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s |\n", k, r.Counters[k], in, rate)
	}
	b.WriteString("\n")
}

// leaseWalkPrefix names the per-trigger lease-walk series.
const leaseWalkPrefix = "sched.lease_walks{"

// counterGrowth returns how much a cumulative counter series grew over its
// points, and how many times it went backwards. The first point is the
// baseline, so counts from before the run (an attached server's history) are
// left out. A counter that went backwards was reset by a server restart, and
// its value after the reset is all growth, as the scraper reads a restart
// elsewhere. It reports false for a series with no points.
func counterGrowth(s *measure.Series) (growth float64, resets int, ok bool) {
	if s == nil || len(s.Points) == 0 {
		return 0, 0, false
	}
	prev := s.Points[0].V
	for _, p := range s.Points[1:] {
		if p.V < prev {
			resets++
			growth += p.V
		} else {
			growth += p.V - prev
		}
		prev = p.V
	}
	return growth, resets, true
}

// summaryLeaseWalks reports the lease walks the scheduler made over the run,
// in total and per finished task. It writes nothing when the server exposed no
// lease-walk counter.
func summaryLeaseWalks(b *strings.Builder, r *Record) {
	total, resets, ok := counterGrowth(findSeries(r, "sched.lease_walks"))
	if !ok {
		return
	}
	terminal := r.Counters[CounterTasksTerminal]
	perTask := func(v float64) string {
		if terminal <= 0 {
			return "-"
		}
		return strconv.FormatFloat(v/float64(terminal), 'f', 2, 64)
	}
	b.WriteString("## Lease walks\n\n")
	fmt.Fprintf(b, "%.0f walks over the run, %s walks per finished task (%d tasks finished).", total, perTask(total), terminal)
	if resets > 0 {
		fmt.Fprintf(b, " Counter resets (server restarts): %d; the walks after each reset are added on.", resets)
	}
	b.WriteString("\n\n")
	writeGrowthTable(b, "Trigger", "Walks", labeledGrowth(r, leaseWalkPrefix), perTask)
	writeGrowthTable(b, "Outcome", "Walks", labeledGrowth(r, leaseWalkOutcomePrefix), perTask)
	summaryLeaseOutcomes(b, r, perTask)
	summaryLeaseMarks(b, r, perTask)
}

// leaseWalkOutcomePrefix names the per-outcome lease-walk series.
const leaseWalkOutcomePrefix = "sched.lease_walk_outcomes{"

// leaseMarkPrefix names the per-event lease-mark series.
const leaseMarkPrefix = "sched.lease_marks{"

// summaryLeaseMarks reports the tasks walks met marked by other walks, by
// event and per finished task, and the time walks spent waiting for other
// walks' leases, in all and per task waited for. It writes nothing when the
// server exposed no lease-mark counter.
func summaryLeaseMarks(b *strings.Builder, r *Record, perTask func(float64) string) {
	byEvent := labeledGrowth(r, leaseMarkPrefix)
	if len(byEvent) == 0 {
		return
	}
	b.WriteString("### Lease marks\n\n")
	writeGrowthTable(b, "Event", "Tasks", byEvent, perTask)
	wait, _, ok := counterGrowth(findSeries(r, "sched.lease_mark_wait_s"))
	if !ok {
		return
	}
	mean := "-"
	if waited := byEvent["waited"]; waited > 0 {
		mean = fmtValue("s", wait/waited)
	}
	fmt.Fprintf(b, "Walks waited %s in all for other walks' leases, %s per task waited for.\n\n", fmtValue("s", wait), mean)
}

// writeGrowthTable writes byLabel as a table of each label's growth, in unit,
// and its growth per finished task, sorted by label. It writes nothing for an
// empty map.
func writeGrowthTable(b *strings.Builder, label, unit string, byLabel map[string]float64, perTask func(float64) string) {
	if len(byLabel) == 0 {
		return
	}
	fmt.Fprintf(b, "| %s | %s | Per finished task |\n|---|---:|---:|\n", label, unit)
	for _, k := range slices.Sorted(maps.Keys(byLabel)) {
		v := byLabel[k]
		fmt.Fprintf(b, "| %s | %.0f | %s |\n", tableCell(k), v, perTask(v))
	}
	b.WriteString("\n")
}

// leaseOutcomePrefix names the per-outcome lease-transaction series.
const leaseOutcomePrefix = "sched.lease_outcomes{"

// labeledGrowth returns the growth of each series named prefix + label + "}",
// by label.
func labeledGrowth(r *Record, prefix string) map[string]float64 {
	out := map[string]float64{}
	for i := range r.Series {
		name := r.Series[i].Name
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, "}") {
			continue
		}
		if v, _, ok := counterGrowth(&r.Series[i]); ok {
			out[strings.TrimSuffix(strings.TrimPrefix(name, prefix), "}")] = v
		}
	}
	return out
}

// summaryLeaseOutcomes reports the lease transactions (LeaseTask calls) the
// walks made, in total, per finished task and by outcome with each outcome's
// share. When the server exposed per-outcome series, the total is their sum,
// so the total agrees with the rows and the shares add up to 100% even when a
// server restart is seen in one outcome's series and missed in another's. The
// lost share is the lease writes spent on a task that was no longer ready:
// canceled or backing off, its job, queue or worker no longer leasable, or
// taken by a walk whose mark this one did not see. It writes nothing when the
// server exposed no lease-outcome counter.
func summaryLeaseOutcomes(b *strings.Builder, r *Record, perTask func(float64) string) {
	total, resets, ok := counterGrowth(findSeries(r, "sched.lease_outcomes"))
	if !ok {
		return
	}
	byOutcome := labeledGrowth(r, leaseOutcomePrefix)
	if len(byOutcome) > 0 {
		total = 0
		for _, v := range byOutcome {
			total += v
		}
	}
	b.WriteString("### Lease transactions\n\n")
	fmt.Fprintf(b, "%.0f lease transactions over the run, %s per finished task.", total, perTask(total))
	if resets > 0 {
		fmt.Fprintf(b, " Counter resets (server restarts): %d; the transactions after each reset are added on.", resets)
	}
	b.WriteString("\n\n")
	if len(byOutcome) == 0 {
		return
	}
	b.WriteString("| Outcome | Transactions | Per finished task | Share |\n|---|---:|---:|---:|\n")
	for _, outcome := range slices.Sorted(maps.Keys(byOutcome)) {
		v := byOutcome[outcome]
		share := "-"
		if total > 0 {
			share = strconv.FormatFloat(100*v/total, 'f', 1, 64) + "%"
		}
		fmt.Fprintf(b, "| %s | %.0f | %s | %s |\n", cellReplacer.Replace(outcome), v, perTask(v), share)
	}
	b.WriteString("\n")
}

func summaryLatency(b *strings.Builder, r *Record) {
	b.WriteString("## Latency\n\n")
	b.WriteString("Histograms cover the whole run, warmup included.\n\n")
	if len(r.Histograms) == 0 {
		b.WriteString("No histograms were recorded.\n\n")
		return
	}
	b.WriteString("| Histogram | n | p50 | p95 | p99 | max |\n|---|---:|---:|---:|---:|---:|\n")
	for _, k := range slices.Sorted(maps.Keys(r.Histograms)) {
		h := r.Histograms[k]
		if h == nil || h.Count() == 0 {
			fmt.Fprintf(b, "| %s | 0 | - | - | - | - |\n", cellReplacer.Replace(k))
			continue
		}
		fmt.Fprintf(b, "| %s | %d | %s | %s | %s | %s |\n", cellReplacer.Replace(k), h.Count(),
			fmtDur(h.Quantile(0.5)), fmtDur(h.Quantile(0.95)), fmtDur(h.Quantile(0.99)), fmtDur(h.Max()))
	}
	b.WriteString("\n")
}

// summarySlowFirstLeases lists the jobs behind first_lease's tail: when each
// was submitted (from the run's start), how long its first lease took, how
// much of that came before the server assigned the task and how much the
// assignment took to reach the worker. It writes nothing for a record without
// any.
func summarySlowFirstLeases(b *strings.Builder, r *Record) {
	if len(r.SlowFirstLeases) == 0 {
		return
	}
	b.WriteString("### Slowest first leases\n\n")
	b.WriteString("| Job | Class | Submitted | First lease | Server assigned | Delivered | Worker |\n|---|---|---:|---:|---:|---:|---|\n")
	for _, l := range r.SlowFirstLeases {
		assigned, delivered := "-", "-"
		if !l.AssignedAt.IsZero() {
			assigned, delivered = fmtDur(l.AssignedAt.Sub(l.SubmittedAt)), fmtDur(l.LeasedAt.Sub(l.AssignedAt))
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s |\n",
			tableCell(l.JobID), tableCell(l.Class), fmtOffset(l.SubmittedAt.Sub(r.Started)),
			fmtDur(l.Wait()), assigned, delivered, orDash(tableCell(l.WorkerID)))
	}
	b.WriteString("\n")
}

func summaryResources(b *strings.Builder, r *Record) {
	b.WriteString("## Server resources\n\n")
	var rows []*measure.Series
	series := r.runSeries()
	for i := range series {
		if matchesAny(series[i].Name, resourceSeries) && len(series[i].Points) > 0 {
			rows = append(rows, &series[i])
		}
	}
	if len(rows) == 0 {
		b.WriteString("No server series were recorded.\n\n")
		return
	}
	slices.SortStableFunc(rows, func(x, y *measure.Series) int { return strings.Compare(x.Name, y.Name) })
	b.WriteString("| Series | Peak | End |\n|---|---:|---:|\n")
	for _, s := range rows {
		peak, _ := seriesPeak(s)
		end := fmtValue(s.Unit, s.Points[len(s.Points)-1].V)
		fmt.Fprintf(b, "| %s | %s | %s |\n", s.Name, fmtValue(s.Unit, peak), end)
	}
	b.WriteString("\n")
}

func summaryGrowth(b *strings.Builder, r *Record) {
	from := r.SteadyFrom()
	b.WriteString("## Growth\n\n")
	fmt.Fprintf(b, "Least-squares slope per hour from %s (the end of warmup).\n\n", from.UTC().Format(time.RFC3339))
	type row struct {
		name, slope string
		r2          float64
	}
	var rows []row
	series := r.runSeries()
	for i := range series {
		s := &series[i]
		if !matchesAny(s.Name, growthSeries) || pointsFrom(s, from) < 2 {
			continue
		}
		slope, r2 := measure.Slope(s.Points, from)
		rows = append(rows, row{s.Name, fmtSigned(s.Unit, slope) + "/h", r2})
	}
	if len(rows) == 0 {
		b.WriteString("No series had two samples after warmup.\n\n")
		return
	}
	slices.SortStableFunc(rows, func(x, y row) int { return strings.Compare(x.name, y.name) })
	b.WriteString("| Series | Slope | R² |\n|---|---:|---:|\n")
	for _, x := range rows {
		fmt.Fprintf(b, "| %s | %s | %.2f |\n", x.name, x.slope, x.r2)
	}
	b.WriteString("\n")
}

// summaryFaults lists the faults a chaos run injected, with their times as
// offsets from the start of submissions. It writes nothing for a run without.
func summaryFaults(b *strings.Builder, r *Record) {
	if len(r.Faults) == 0 {
		return
	}
	b.WriteString("## Faults\n\n")
	b.WriteString("Start and Healed are offsets from the start of submissions.\n\n")
	b.WriteString("| # | Kind | Target | Start | Healed | Error |\n|---|---|---|---:|---:|---|\n")
	for _, f := range r.Faults {
		healed := "never"
		if !f.Healed.IsZero() {
			healed = fmtOffset(f.Healed.Sub(r.Started))
		}
		fmt.Fprintf(b, "| %d | %s | %s | %s | %s | %s |\n",
			f.Index, f.Kind, tableCell(f.Target), fmtOffset(f.Start.Sub(r.Started)), healed, orDash(tableCell(f.Error)))
	}
	b.WriteString("\n")
	summaryFaultDetails(b, r.Faults)
}

// lineReplacer keeps free text on one list line.
var lineReplacer = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// summaryFaultDetails lists, under the faults table, the workers a revoke hit
// and what the controller observed, for each fault that has either.
func summaryFaultDetails(b *strings.Builder, faults []FaultRecord) {
	wrote := false
	for _, f := range faults {
		if len(f.Workers) > 0 {
			fmt.Fprintf(b, "- Fault #%d workers: %s\n", f.Index, lineReplacer.Replace(strings.Join(f.Workers, ", ")))
			wrote = true
		}
		if len(f.Notes) > 0 {
			fmt.Fprintf(b, "- Fault #%d notes: %s\n", f.Index, lineReplacer.Replace(strings.Join(f.Notes, "; ")))
			wrote = true
		}
	}
	if wrote {
		b.WriteString("\n")
	}
}

// cellReplacer keeps free text inside one markdown table cell: a pipe would
// start another cell and a line break would end the row, and errors.Join puts
// one between the errors it joins.
var cellReplacer = strings.NewReplacer("|", `\|`, "\r\n", " ", "\n", " ", "\r", " ")

func tableCell(s string) string { return cellReplacer.Replace(s) }

func fmtOffset(d time.Duration) string {
	if d < 0 {
		return fmtDur(d)
	}
	return "+" + fmtDur(d)
}

// summaryRework reports the work the faults made the farm do twice. It writes
// nothing for a run that did not measure it.
func summaryRework(b *strings.Builder, r *Record) {
	if r.Rework == nil {
		return
	}
	b.WriteString("## Rework\n\n")
	fmt.Fprintf(b, "%d attempts, %.1fs of work", r.Rework.Attempts, r.Rework.Seconds)
	if len(r.Rework.ByFault) > 0 {
		var parts []string
		for _, i := range slices.Sorted(maps.Keys(r.Rework.ByFault)) {
			parts = append(parts, fmt.Sprintf("#%d %d", i, r.Rework.ByFault[i]))
		}
		fmt.Fprintf(b, "; by fault: %s", strings.Join(parts, ", "))
	}
	b.WriteString("\n\n")
	for _, e := range r.Rework.Examples {
		fmt.Fprintf(b, "- %s\n", e)
	}
	if len(r.Rework.Examples) > 0 {
		b.WriteString("\n")
	}
}

// summaryReclaims reports the attempts the server took back from a worker. It
// writes nothing for a run that did not measure them.
func summaryReclaims(b *strings.Builder, r *Record) {
	if r.Reclaims == nil {
		return
	}
	b.WriteString("## Reclaims\n\n")
	fmt.Fprintf(b, "%d attempts", r.Reclaims.Attempts)
	if len(r.Reclaims.ByReason) > 0 {
		var parts []string
		for _, why := range slices.Sorted(maps.Keys(r.Reclaims.ByReason)) {
			parts = append(parts, fmt.Sprintf("%s %d", why, r.Reclaims.ByReason[why]))
		}
		fmt.Fprintf(b, "; by reason: %s", strings.Join(parts, ", "))
	}
	b.WriteString("\n\n")
	for _, e := range r.Reclaims.Examples {
		fmt.Fprintf(b, "- %s\n", e)
	}
	if len(r.Reclaims.Examples) > 0 {
		b.WriteString("\n")
	}
}

func summaryInvariants(b *strings.Builder, r *Record) {
	b.WriteString("## Invariants\n\n")
	if len(r.Invariants) == 0 {
		if !r.Complete {
			b.WriteString("Not run (interrupted): the run ended before its invariants were checked.\n\n")
		} else {
			b.WriteString("No invariants were checked.\n\n")
		}
		return
	}
	for _, inv := range r.Invariants {
		status := "PASS"
		switch {
		case inv.Known != "":
			status = "known (" + inv.Known + ")"
		case inv.Unmeasured:
			status = "UNMEASURED"
		case !inv.OK:
			status = "FAIL"
		}
		fmt.Fprintf(b, "- %s %s\n", status, inv.Name)
		for _, e := range inv.Evidence {
			fmt.Fprintf(b, "  - %s\n", e)
		}
	}
	b.WriteString("\n")
}

func summaryFindings(b *strings.Builder, r *Record) {
	b.WriteString("## Findings\n\n")
	if len(r.Findings) == 0 {
		b.WriteString("None.\n\n")
		return
	}
	for _, f := range r.Findings {
		fmt.Fprintf(b, "- [%s] %s: %s\n", f.Severity, f.Rule, f.Message)
	}
	b.WriteString("\n")
}

func summaryUnavailable(b *strings.Builder, r *Record) {
	b.WriteString("## Unavailable\n\n")
	if len(r.Unavailable) == 0 {
		b.WriteString("None.\n")
		return
	}
	for _, u := range r.Unavailable {
		fmt.Fprintf(b, "- %s\n", u)
	}
}

func secondsToDuration(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// fmtDur renders a duration for people: 1.234s, 850ms, 12.5ms, 1m30.4s.
func fmtDur(d time.Duration) string {
	switch {
	case d >= time.Second || d <= -time.Second:
		return d.Round(time.Millisecond).String()
	case d >= time.Millisecond || d <= -time.Millisecond:
		return d.Round(time.Microsecond).String()
	}
	return d.String()
}

// fmtBytes renders a byte count with a binary unit: 512 B, 1.5 KiB, 200.0 MiB.
func fmtBytes(v float64) string {
	abs := math.Abs(v)
	if abs < 1024 {
		return fmt.Sprintf("%.0f B", v)
	}
	unit := "KiB"
	v /= 1024
	for _, next := range []string{"MiB", "GiB", "TiB"} {
		if math.Abs(v) < 1024 {
			break
		}
		v /= 1024
		unit = next
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}

// fmtValue renders a sample by its unit.
func fmtValue(unit string, v float64) string {
	switch unit {
	case "bytes":
		return fmtBytes(v)
	case "s":
		return fmtDur(secondsToDuration(v))
	case "cores":
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
	if v == math.Trunc(v) {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// fmtSigned is fmtValue with a leading + on a positive value.
func fmtSigned(unit string, v float64) string {
	s := fmtValue(unit, v)
	if v > 0 {
		return "+" + s
	}
	return s
}

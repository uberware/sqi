// SPDX-License-Identifier: AGPL-3.0-or-later

package report

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/loadtest/measure"
	"github.com/uberware/sqi/internal/loadtest/verify"
)

// goldenRecord is a fixed record with every summary section populated.
func goldenRecord() *Record {
	r := baseRecord()
	r.Env = Env{OS: "linux", Arch: "amd64", CPUs: 8, SQIVersion: "v0.4.0", Commit: "abc1234", Store: "sqlite", Flags: []string{"--seed", "7"}}
	r.Ended = t0.Add(12 * time.Minute)
	r.Histograms[HistSubmitLatency] = hist(5*time.Millisecond, 8*time.Millisecond, 12*time.Millisecond)
	r.Histograms[HistFirstLease] = hist(850*time.Millisecond, 1234*time.Millisecond)
	r.Histograms[HistRESTPrefix+"jobs-list"] = hist(40 * time.Millisecond)
	r.Histograms[HistWSLag] = measure.NewHistogram()
	r.Counters = map[string]int64{
		"jobs.submitted":    600,
		"tasks.terminal":    12000,
		CounterWorkersLive:  100,
		"submit.status.201": 600,
	}
	// What the counters held when warmup ended, two minutes in.
	r.SteadyCounters = map[string]int64{
		"jobs.submitted":    120,
		"tasks.terminal":    2400,
		CounterWorkersLive:  100,
		"submit.status.201": 120,
	}
	// Submissions stopped ten minutes in; the jobs drained over two more.
	r.WindowEnd = t0.Add(10 * time.Minute)
	r.WindowCounters = map[string]int64{
		"jobs.submitted":    504,
		"tasks.terminal":    10080,
		CounterWorkersLive:  100,
		"submit.status.201": 504,
	}
	r.Series = []measure.Series{
		ramp("server.rss_bytes", "bytes", 12, time.Minute, 200<<20, 4<<20),
		ramp("server.goroutines", "count", 12, time.Minute, 1000, 0),
		ramp("server.cpu_cores", "cores", 12, time.Minute, 1.0, 0.1),
		values("server.gc_pause_p99_s", "s", time.Minute, 0.001, 0.0035, 0.002),
		values("disk.sqlite_wal_bytes", "bytes", time.Minute, 1000, 5000, 2000, 6000),
		values("store.wal_checkpoint_partial_streak", "checkpoints", time.Minute, 0, 4, 1),
		values("sched.queue_depth{default}", "tasks", time.Minute, 10, 500, 0),
		values("gen.cpu_cores", "cores", time.Minute, 0.5, 1.5, 0.75),
		values("gen.sched_lag_p99_s", "s", time.Minute, 0.01, 0.2, 0.05),
	}
	r.Invariants = []verify.Result{
		okResult("terminal"),
		{Name: "logs", OK: false, Evidence: []string{"task t1: sent 10 lines, server returned 9"}},
	}
	r.Unavailable = []string{"pg.db_bytes: not a PostgreSQL run"}
	r.Findings = []Finding{{Rule: RuleWALCheckpointsBehind, Severity: SeverityWarn, Message: "4 periodic WAL checkpoints in a row could not move every page"}}
	return r
}

func TestSummary_Golden(t *testing.T) {
	var sb strings.Builder
	if err := writeSummary(&sb, goldenRecord()); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/summary.golden.md")
	if err != nil {
		t.Fatal(err)
	}
	// Git on Windows may check the golden file out with CRLF line endings.
	if got, w := sb.String(), strings.ReplaceAll(string(want), "\r\n", "\n"); got != w {
		t.Fatalf("summary differs from testdata/summary.golden.md\n--- got ---\n%s\n--- want ---\n%s", got, w)
	}
}

func TestSummary_ThroughputMethods(t *testing.T) {
	// Submissions ran for 10 minutes, then the jobs drained for 2. 10080
	// tasks had finished when submissions stopped, 2400 of them by the end of
	// the 2 minute warmup: 7680 tasks over the 480 s steady window is 16/s,
	// where the average from the start to the end of submissions is 10080
	// over 600 s, 16.80/s. Neither counts the drain.
	steady := goldenRecord()
	average := goldenRecord()
	average.SteadyCounters = nil
	for _, tc := range []struct {
		name string
		rec  *Record
		want []string
	}{
		{"steady window", steady, []string{"steady-window rates", "(8m0s)", "| tasks.terminal | 12000 | 7680 | 16.00 |", "| jobs.submitted | 600 | 384 | 0.80 |", "| workers.live | 100 | - | - |", "drain 2m0s"}},
		{"run average", average, []string{"run averages", "| tasks.terminal | 12000 | 10080 | 16.80 |", "warmup included"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sb strings.Builder
			if err := writeSummary(&sb, tc.rec); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(sb.String(), want) {
					t.Errorf("summary lacks %q:\n%s", want, sb.String())
				}
			}
			if !strings.Contains(sb.String(), "Histograms cover the whole run, warmup included.") {
				t.Error("the Latency section must say its histograms include warmup")
			}
		})
	}
}

func TestSummary_Invalid(t *testing.T) {
	r := baseRecord()
	r.Valid, r.Complete, r.InvalidReason = false, false, "generator saturated: CPU 3.1 cores"
	var sb strings.Builder
	if err := writeSummary(&sb, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"INVALID", "generator saturated: CPU 3.1 cores", "INCOMPLETE"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, sb.String())
		}
	}
}

func TestFmtDur(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want string
	}{
		{1234 * time.Millisecond, "1.234s"},
		{850 * time.Millisecond, "850ms"},
		{12500 * time.Microsecond, "12.5ms"},
		{0, "0s"},
		{90*time.Second + 400*time.Millisecond, "1m30.4s"},
	} {
		if got := fmtDur(tc.d); got != tc.want {
			t.Errorf("fmtDur(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestFmtBytes(t *testing.T) {
	for _, tc := range []struct {
		v    float64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1536, "1.5 KiB"},
		{200 << 20, "200.0 MiB"},
		{-3 << 30, "-3.0 GiB"},
	} {
		if got := fmtBytes(tc.v); got != tc.want {
			t.Errorf("fmtBytes(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestSummary_InvariantsNotRun(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
		want     string
	}{
		{"interrupted", false, "Not run (interrupted)"},
		{"complete with none", true, "No invariants were checked."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRecord()
			r.Complete, r.Invariants = tc.complete, nil
			var b strings.Builder
			if err := writeSummary(&b, r); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(b.String(), tc.want) {
				t.Errorf("summary lacks %q:\n%s", tc.want, b.String())
			}
		})
	}
}

// TestSummary_FaultsTableEscapesCells proves an error with a pipe or a line
// break, as errors.Join produces, stays inside its table row.
func TestSummary_FaultsTableEscapesCells(t *testing.T) {
	r := baseRecord()
	r.Faults = []FaultRecord{{
		Index: 0, Kind: "kill", Target: "group a|b", Start: t0.Add(time.Second),
		Error: "kill worker 0: refused\r\nkill worker 1: a | b\nthird",
	}}
	var b strings.Builder
	if err := writeSummary(&b, r); err != nil {
		t.Fatal(err)
	}
	want := "| 0 | kill | group a\\|b | +1s | never | kill worker 0: refused kill worker 1: a \\| b third |\n"
	if !strings.Contains(b.String(), want) {
		t.Errorf("summary lacks %q:\n%s", want, b.String())
	}
}

// TestSummary_FaultNotesAndWorkers proves a fault's revoked workers and
// observations print under the table, and that a fault without either adds
// nothing.
func TestSummary_FaultNotesAndWorkers(t *testing.T) {
	r := baseRecord()
	r.Faults = []FaultRecord{
		{Index: 0, Kind: "kill", Target: "server", Start: t0.Add(time.Second), Healed: t0.Add(2 * time.Second)},
		{
			Index: 1, Kind: "revoke", Target: "group render (real 0,1)", Start: t0.Add(3 * time.Second),
			Workers: []string{"w-a", "w-b"},
			Notes:   []string{"+0s: ready", "+12s: 503 degraded\nsecond line"},
		},
	}
	var b strings.Builder
	if err := writeSummary(&b, r); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{
		"- Fault #1 workers: w-a, w-b\n",
		"- Fault #1 notes: +0s: ready; +12s: 503 degraded second line\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Fault #0 workers") || strings.Contains(got, "Fault #0 notes") {
		t.Errorf("a fault with neither workers nor notes printed a line:\n%s", got)
	}
}

func TestSummary_RendersFaultsReworkAndKnown(t *testing.T) {
	r := baseRecord()
	r.Faults = []FaultRecord{
		{Index: 0, Kind: "kill", Target: "server", Start: t0.Add(90 * time.Second), Healed: t0.Add(2 * time.Minute)},
		{Index: 1, Kind: "stall", Target: "group render (real 0,1)", Start: t0.Add(5 * time.Minute), Error: "pause failed"},
	}
	r.Rework = &Rework{Attempts: 3, Seconds: 12.5, ByFault: map[int]int{1: 1, 0: 2}}
	r.Reclaims = &Reclaims{Attempts: 2, ByReason: map[string]int{"worker restarted": 1, "worker went offline": 1}, Examples: []string{"attempt a1 of task t1"}}
	r.Invariants = []verify.Result{
		okResult("terminal"),
		{Name: "caps", OK: true, Known: "H13f1", Evidence: []string{"pool over its cap"}},
		{Name: "store-integrity", Evidence: []string{"open the store: boom"}, Unmeasured: true},
	}
	var b strings.Builder
	if err := writeSummary(&b, r); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{
		"## Faults\n",
		"| # | Kind | Target | Start | Healed | Error |",
		"| 0 | kill | server | +1m30s | +2m0s | - |",
		"| 1 | stall | group render (real 0,1) | +5m0s | never | pause failed |",
		"## Rework\n",
		"3 attempts, 12.5s of work; by fault: #0 2, #1 1",
		"- known (H13f1) caps\n  - pool over its cap\n",
		"## Reclaims\n",
		"2 attempts; by reason: worker restarted 1, worker went offline 1",
		"- attempt a1 of task t1\n",
		"- UNMEASURED store-integrity\n  - open the store: boom\n",
		"- PASS terminal\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "## Faults") > strings.Index(got, "## Invariants") {
		t.Error("Faults should come before Invariants")
	}
	// A run without faults or rework has neither section.
	b.Reset()
	if err := writeSummary(&b, baseRecord()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "## Faults") || strings.Contains(b.String(), "## Rework") || strings.Contains(b.String(), "## Reclaims") {
		t.Errorf("a plain run rendered chaos sections:\n%s", b.String())
	}
}

func TestSummaryLeaseWalks(t *testing.T) {
	tests := []struct {
		name     string
		series   []measure.Series
		terminal int64
		want     []string
		absent   bool
	}{
		{
			name: "walks per finished task, from the first point",
			series: []measure.Series{
				values("sched.lease_walks", "walks", time.Minute, 100, 1300),
				values("sched.lease_walks{fresh}", "walks", time.Minute, 100, 900),
				values("sched.lease_walks{sweep}", "walks", time.Minute, 0, 400),
			},
			terminal: 400,
			want: []string{
				"## Lease walks",
				"1200 walks over the run, 3.00 walks per finished task (400 tasks finished).\n",
				"| fresh | 800 | 2.00 |",
				"| sweep | 400 | 1.00 |",
			},
		},
		{
			name: "an attached server's walks from before the run are left out",
			series: []measure.Series{
				values("sched.lease_walks", "walks", time.Minute, 5000, 5100, 5400),
				values("sched.lease_walks{fresh}", "walks", time.Minute, 5000, 5100, 5400),
			},
			terminal: 200,
			want: []string{
				"400 walks over the run, 2.00 walks per finished task",
				"| fresh | 400 | 2.00 |",
			},
		},
		{
			name: "a server restart mid-run",
			series: []measure.Series{
				values("sched.lease_walks", "walks", time.Minute, 100, 600, 50, 250),
				values("sched.lease_walks{handoff}", "walks", time.Minute, 100, 600, 50, 250),
			},
			terminal: 300,
			want: []string{
				"750 walks over the run, 2.50 walks per finished task (300 tasks finished). " +
					"Counter resets (server restarts): 1; the walks after each reset are added on.",
				"| handoff | 750 | 2.50 |",
			},
		},
		{
			name:     "series absent",
			terminal: 400,
			absent:   true,
		},
		{
			name: "no terminal tasks",
			series: []measure.Series{
				values("sched.lease_walks", "walks", time.Minute, 0, 30),
				values("sched.lease_walks{fresh}", "walks", time.Minute, 0, 30),
			},
			terminal: 0,
			want:     []string{"## Lease walks", "30 walks over the run, - walks per finished task", "| fresh | 30 | - |"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRecord()
			r.Series = tc.series
			r.Counters = map[string]int64{CounterTasksTerminal: tc.terminal}
			var sb strings.Builder
			summaryLeaseWalks(&sb, r)
			got := sb.String()
			if tc.absent {
				if got != "" {
					t.Fatalf("want no section, got %q", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
		})
	}
}

func TestSummaryLeaseOutcomes(t *testing.T) {
	walks := values("sched.lease_walks", "walks", time.Minute, 0, 10)
	tests := []struct {
		name     string
		series   []measure.Series
		terminal int64
		want     []string
		absent   bool
	}{
		{
			name: "outcomes per finished task and share",
			series: []measure.Series{
				walks,
				values("sched.lease_outcomes", "leases", time.Minute, 0, 150),
				values("sched.lease_outcomes{leased}", "leases", time.Minute, 0, 100),
				values("sched.lease_outcomes{lost}", "leases", time.Minute, 0, 50),
			},
			terminal: 100,
			want: []string{
				"### Lease transactions",
				"150 lease transactions over the run, 1.50 per finished task.\n",
				"| Outcome | Transactions | Per finished task | Share |",
				"| leased | 100 | 1.00 | 66.7% |",
				"| lost | 50 | 0.50 | 33.3% |",
			},
		},
		{
			name: "a server restart mid-run",
			series: []measure.Series{
				walks,
				values("sched.lease_outcomes", "leases", time.Minute, 100, 600, 50, 250),
				values("sched.lease_outcomes{lost}", "leases", time.Minute, 100, 600, 50, 250),
			},
			terminal: 300,
			want: []string{
				"750 lease transactions over the run, 2.50 per finished task. " +
					"Counter resets (server restarts): 1; the transactions after each reset are added on.",
				"| lost | 750 | 2.50 | 100.0% |",
			},
		},
		{
			// A restart seen in one outcome's series and missed in another's
			// (a series that is higher after the restart than before it): the
			// total and the shares are of the outcomes' sum, so the shares add
			// up to 100% and the total agrees with the rows.
			name: "shares of a restart seen in one outcome only",
			series: []measure.Series{
				walks,
				values("sched.lease_outcomes", "leases", time.Minute, 100, 600, 700),
				values("sched.lease_outcomes{lost}", "leases", time.Minute, 50, 300, 20),
				values("sched.lease_outcomes{leased}", "leases", time.Minute, 50, 300, 680),
			},
			terminal: 100,
			want: []string{
				"900 lease transactions over the run, 9.00 per finished task.",
				"| leased | 630 | 6.30 | 70.0% |",
				"| lost | 270 | 2.70 | 30.0% |",
			},
		},
		{
			// An outcome that never happened keeps its row, at zero; with no
			// transactions at all, no share is computed.
			name: "zero rows",
			series: []measure.Series{
				walks,
				values("sched.lease_outcomes", "leases", time.Minute, 0, 0),
				values("sched.lease_outcomes{leased}", "leases", time.Minute, 0, 0),
				values("sched.lease_outcomes{pool_full}", "leases", time.Minute, 0, 0),
			},
			terminal: 10,
			want: []string{
				"0 lease transactions over the run, 0.00 per finished task.",
				"| leased | 0 | 0.00 | - |",
				"| pool_full | 0 | 0.00 | - |",
			},
		},
		{
			name:     "a server without the counter",
			series:   []measure.Series{walks},
			terminal: 100,
			absent:   true,
		},
		{
			name: "no finished tasks",
			series: []measure.Series{
				walks,
				values("sched.lease_outcomes", "leases", time.Minute, 0, 4),
				values("sched.lease_outcomes{lost}", "leases", time.Minute, 0, 1),
				values("sched.lease_outcomes{leased}", "leases", time.Minute, 0, 3),
			},
			terminal: 0,
			want: []string{
				"4 lease transactions over the run, - per finished task.",
				"| lost | 1 | - | 25.0% |",
				"| leased | 3 | - | 75.0% |",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRecord()
			r.Series = tc.series
			r.Counters = map[string]int64{CounterTasksTerminal: tc.terminal}
			var sb strings.Builder
			summaryLeaseWalks(&sb, r)
			got := sb.String()
			if !strings.Contains(got, "## Lease walks") {
				t.Fatalf("no lease walks section:\n%s", got)
			}
			if tc.absent {
				if strings.Contains(got, "Lease transactions") {
					t.Fatalf("want no lease transactions, got:\n%s", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
		})
	}
}

func TestSummaryLeaseWalkOutcomes(t *testing.T) {
	r := baseRecord()
	r.Series = []measure.Series{
		values("sched.lease_walks", "walks", time.Minute, 0, 10),
		values("sched.lease_walk_outcomes{leased}", "walks", time.Minute, 0, 4),
		values("sched.lease_walk_outcomes{blocked}", "walks", time.Minute, 0, 6),
	}
	r.Counters = map[string]int64{CounterTasksTerminal: 4}
	var sb strings.Builder
	summaryLeaseWalks(&sb, r)
	got := sb.String()
	for _, w := range []string{
		"| Outcome | Walks | Per finished task |\n|---|---:|---:|\n| blocked | 6 | 1.50 |\n| leased | 4 | 1.00 |\n",
	} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func TestSummaryLeaseMarks(t *testing.T) {
	walks := values("sched.lease_walks", "walks", time.Minute, 0, 10)
	tests := []struct {
		name     string
		series   []measure.Series
		terminal int64
		want     []string
		absent   bool
	}{
		{
			name: "events per finished task and the wait",
			series: []measure.Series{
				walks,
				values("sched.lease_marks{deferred}", "events", time.Minute, 0, 40),
				values("sched.lease_marks{passed_over}", "events", time.Minute, 0, 30),
				values("sched.lease_marks{waited}", "events", time.Minute, 0, 8),
				values("sched.lease_marks{budget_spent}", "events", time.Minute, 0, 1),
				values("sched.lease_mark_wait_s", "s", time.Minute, 0, 0.4),
			},
			terminal: 100,
			want: []string{
				"### Lease marks",
				"| Event | Tasks | Per finished task |\n|---|---:|---:|\n" +
					"| budget_spent | 1 | 0.01 |\n| deferred | 40 | 0.40 |\n| passed_over | 30 | 0.30 |\n| waited | 8 | 0.08 |\n",
				"Walks waited 400ms in all for other walks' leases, 50ms per task waited for.",
			},
		},
		{
			name: "no waits",
			series: []measure.Series{
				walks,
				values("sched.lease_marks{deferred}", "events", time.Minute, 0, 2),
				values("sched.lease_marks{waited}", "events", time.Minute, 0, 0),
				values("sched.lease_mark_wait_s", "s", time.Minute, 0, 0),
			},
			terminal: 100,
			want:     []string{"Walks waited 0s in all for other walks' leases, - per task waited for."},
		},
		{
			name:     "a server without the counter",
			series:   []measure.Series{walks},
			terminal: 100,
			absent:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRecord()
			r.Series = tc.series
			r.Counters = map[string]int64{CounterTasksTerminal: tc.terminal}
			var sb strings.Builder
			summaryLeaseWalks(&sb, r)
			got := sb.String()
			if tc.absent {
				if strings.Contains(got, "Lease marks") {
					t.Fatalf("want no lease marks, got:\n%s", got)
				}
				return
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
		})
	}
}

func TestSummarySlowFirstLeases(t *testing.T) {
	r := baseRecord()
	r.SlowFirstLeases = []SlowFirstLease{
		{
			JobID: "job-1", Class: "comp", SubmittedAt: t0.Add(90 * time.Second), AcceptedAt: t0.Add(90*time.Second + 20*time.Millisecond),
			AssignedAt: t0.Add(92 * time.Second), LeasedAt: t0.Add(92*time.Second + 5*time.Millisecond), WorkerID: "w-7",
		},
		{JobID: "job-2", Class: "shot-render", SubmittedAt: t0.Add(5 * time.Second), LeasedAt: t0.Add(6 * time.Second)},
	}
	var sb strings.Builder
	summarySlowFirstLeases(&sb, r)
	got := sb.String()
	want := "### Slowest first leases\n\n" +
		"| Job | Class | Submitted | First lease | Server assigned | Delivered | Worker |\n|---|---|---:|---:|---:|---:|---|\n" +
		"| job-1 | comp | +1m30s | 2.005s | 2s | 5ms | w-7 |\n" +
		"| job-2 | shot-render | +5s | 1s | - | - | - |\n\n"
	if !strings.Contains(got, want) {
		t.Errorf("missing\n%s\nin:\n%s", want, got)
	}

	r.SlowFirstLeases = nil
	sb.Reset()
	summarySlowFirstLeases(&sb, r)
	if strings.Contains(sb.String(), "Slowest first leases") {
		t.Errorf("want no slow first leases without any, got:\n%s", sb.String())
	}
}

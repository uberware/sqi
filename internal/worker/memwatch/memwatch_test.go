// SPDX-License-Identifier: AGPL-3.0-or-later

package memwatch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/proctree"
)

const mib = 1 << 20

// fakeSource is a process table the tests edit between ticks.
type fakeSource struct {
	forgotten []int
	mu        sync.Mutex
	procs     []proctree.Proc
	mem       map[int]uint64
	peak      map[int]uint64
	tokens    map[int]string
	listErr   error
	memErr    map[int]error
	onToken   func()       // called before each token read, outside the lock
	reused    map[int]bool // PIDs whose listed record is of an exited process
}

func newFake() *fakeSource {
	return &fakeSource{mem: map[int]uint64{}, peak: map[int]uint64{}, tokens: map[int]string{}, memErr: map[int]error{}}
}

// run adds (or replaces) process pid with the given parent, group, start and
// memory in MiB.
func (f *fakeSource) run(pid, ppid, pgid int, start uint64, mb uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exitLocked(pid)
	f.procs = append(f.procs, proctree.Proc{PID: pid, PPID: ppid, PGID: pgid, Start: start})
	f.mem[pid] = mb * mib
}

func (f *fakeSource) exit(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exitLocked(pid)
}

func (f *fakeSource) exitLocked(pid int) {
	out := f.procs[:0]
	for _, p := range f.procs {
		if p.PID != pid {
			out = append(out, p)
		}
	}
	f.procs = out
	delete(f.mem, pid)
}

func (f *fakeSource) list() ([]proctree.Proc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]proctree.Proc(nil), f.procs...), nil
}

func (f *fakeSource) memory(pid int) (uint64, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.memErr[pid]; err != nil {
		return 0, 0, err
	}
	cur, ok := f.mem[pid]
	if !ok {
		return 0, 0, fmt.Errorf("process %d: %w", pid, proctree.ErrGone)
	}
	return cur, f.peak[pid], nil
}

func (f *fakeSource) token(pid int) (string, bool, error) {
	if f.onToken != nil {
		f.onToken()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens[pid], true, nil
}

func (f *fakeSource) forget(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.forgotten = append(f.forgotten, pid)
}

func (f *fakeSource) current(p proctree.Proc) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.reused[p.PID]
}

// fakeJob is a Windows job object's reading.
type fakeJob struct {
	cur, peak uint64
	err       error
	closed    bool
	retained  bool
}

func (j *fakeJob) JobMemory() (uint64, uint64, error) { return j.cur, j.peak, j.err }
func (j *fakeJob) Close() error                       { j.closed = true; return nil }
func (j *fakeJob) Retain()                            { j.retained = true }

func newTestSampler(src source) *Sampler { return newSampler(Config{}, src) }

// Keys for a meter's trees: the fake source stands in for their processes.
var envKey, taskKey = new(proctree.Tree), new(proctree.Tree)

func peakOf(t *testing.T, m *Meter) uint64 {
	t.Helper()
	peak, ok := m.Close()
	if !ok {
		t.Fatal("Close: no value")
	}
	return uint64(peak)
}

func TestMembers_GroupMembers(t *testing.T) {
	table := []proctree.Proc{{PID: 10, PPID: 1, PGID: 10, Start: 5}, {PID: 11, PPID: 10, PGID: 10, Start: 6}, {PID: 12, PPID: 1, PGID: 12, Start: 7}}
	got := members(newProcIndex(table), 10, nil, listed)
	if len(got) != 2 || !got[procKey{10, 5}] || !got[procKey{11, 6}] {
		t.Errorf("members = %v, want pids 10 and 11", got)
	}
}

func TestMembers_ChildAndGrandchildSameTick(t *testing.T) {
	// 20 left the group (setsid) and started 30, which did the same; both
	// appear for the first time in one listing, grandchild listed first.
	table := []proctree.Proc{{PID: 30, PPID: 20, PGID: 30, Start: 9}, {PID: 20, PPID: 10, PGID: 20, Start: 8}, {PID: 10, PPID: 1, PGID: 10, Start: 5}}
	got := members(newProcIndex(table), 10, nil, listed)
	if len(got) != 3 {
		t.Errorf("members = %v, want 10, 20 and 30", got)
	}
}

func TestMembers_ReusedPIDWithNewStartIsNotKnown(t *testing.T) {
	known := map[procKey]bool{{40, 3}: true}
	table := []proctree.Proc{{PID: 40, PPID: 1, PGID: 40, Start: 99}}
	if got := members(newProcIndex(table), 10, known, listed); len(got) != 0 {
		t.Errorf("members = %v, want none: pid 40 was reused", got)
	}
}

func TestMeter_SumsTreesPerTick(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 300) // environment tree
	src.run(20, 1, 20, 2, 100) // task tree
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "")
	m.addGroup(taskKey, 20, "")
	s.tick()
	if got := peakOf(t, m); got != 400*mib {
		t.Errorf("peak = %d MiB, want 400", got/mib)
	}
}

func TestMeter_PeakIsMaxOverTicks(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 100)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "")
	for _, mb := range []uint64{500, 200} {
		src.mu.Lock()
		src.mem[10] = mb * mib
		src.mu.Unlock()
		s.tick()
	}
	if got := peakOf(t, m); got != 500*mib {
		t.Errorf("peak = %d MiB, want 500", got/mib)
	}
}

func TestMeter_AdoptsSetsidChildSeenThroughParent(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 1)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "")
	src.run(11, 10, 11, 2, 200) // the daemon calls setsid
	s.tick()
	src.exit(10) // the launcher exits; the daemon is reparented
	src.run(11, 1, 11, 2, 250)
	s.tick()
	if got := peakOf(t, m); got != 250*mib {
		t.Errorf("peak = %d MiB, want 250 (the daemon after its launcher exited)", got/mib)
	}
}

func TestMeter_TokenScanAdoptsEscapedProcess(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 5, 1)
	src.tokens[10] = "tok"
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "tok")
	// The daemon and its launcher came and went between ticks: it is never
	// seen with a member parent.
	src.run(12, 1, 12, 6, 300)
	src.tokens[12] = "tok"
	src.run(13, 1, 13, 7, 999) // unrelated, other token
	src.tokens[13] = "other"
	src.run(14, 1, 14, 1, 999) // same token but started before the action
	src.tokens[14] = "tok"
	src.exit(10)
	m.ActionExited(envKey)
	s.tick()
	if got := peakOf(t, m); got != 300*mib {
		t.Errorf("peak = %d MiB, want 300 (only the adopted daemon)", got/mib)
	}
}

func TestMeter_EmptyTreeIsDroppedForGood(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 50)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "")
	src.exit(10)
	s.tick()                   // the group is empty: dropped
	src.run(10, 1, 10, 9, 700) // pid and pgid reused by an unrelated process
	s.tick()
	if got := peakOf(t, m); got != 50*mib {
		t.Errorf("peak = %d MiB, want 50", got/mib)
	}
}

func TestMeter_FloorRaisesPeak(t *testing.T) {
	s := newTestSampler(newFake())
	m := s.NewMeter()
	m.addJob(taskKey, &fakeJob{cur: 300 * mib, peak: 800 * mib})
	s.tick()
	if got := peakOf(t, m); got != 800*mib {
		t.Errorf("peak = %d MiB, want the job's 800", got/mib)
	}
}

func TestMeter_LifetimePeakOfMemberIsAFloor(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 100)
	src.peak[10] = 900 * mib
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "")
	if got := peakOf(t, m); got != 900*mib {
		t.Errorf("peak = %d MiB, want the member's lifetime 900", got/mib)
	}
}

func TestMeter_JobsAndGroupsSum(t *testing.T) {
	s := newTestSampler(newFake())
	m := s.NewMeter()
	m.addJob(envKey, &fakeJob{cur: 200 * mib, peak: 200 * mib})
	m.addJob(taskKey, &fakeJob{cur: 100 * mib, peak: 100 * mib})
	s.tick()
	if got := peakOf(t, m); got != 300*mib {
		t.Errorf("peak = %d MiB, want 300", got/mib)
	}
}

func TestMeter_NoSampleNoValue(t *testing.T) {
	src := newFake()
	src.listErr = errors.New("no /proc")
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "")
	s.tick()
	if _, ok := m.Close(); ok {
		t.Error("Close reported a value with no successful sample")
	}
}

func TestMeter_UnreadableMemberContributesNothing(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 100)
	src.run(11, 10, 10, 2, 400)
	src.memErr[11] = errors.New("permission denied")
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "")
	if got := peakOf(t, m); got != 100*mib {
		t.Errorf("peak = %d MiB, want 100", got/mib)
	}
}

func TestMeter_DoneStopsMeasuringTree(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 1, 100)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "")
	m.Done(taskKey)
	src.mu.Lock()
	src.mem[10] = 900 * mib
	src.mu.Unlock()
	s.tick()
	if got := peakOf(t, m); got != 100*mib {
		t.Errorf("peak = %d MiB, want 100 (read before Done)", got/mib)
	}
}

func TestMeter_DoneReadsJobPeak(t *testing.T) {
	s := newTestSampler(newFake())
	m := s.NewMeter()
	job := &fakeJob{cur: 10 * mib, peak: 10 * mib}
	m.addJob(taskKey, job)
	job.peak = 600 * mib // a spike between ticks
	m.Done(taskKey)
	if got := peakOf(t, m); got != 600*mib {
		t.Errorf("peak = %d MiB, want 600", got/mib)
	}
}

func TestMeter_CloseClosesJobsAndIsIdempotent(t *testing.T) {
	s := newTestSampler(newFake())
	m := s.NewMeter()
	job := &fakeJob{cur: 5 * mib, peak: 5 * mib}
	m.addJob(envKey, job)
	first, ok1 := m.Close()
	second, ok2 := m.Close()
	if !job.closed {
		t.Error("Close left the job open")
	}
	if first != second || ok1 != ok2 {
		t.Errorf("second Close = (%d,%v), first (%d,%v)", second, ok2, first, ok1)
	}
	s.tick() // a closed meter is no longer sampled
}

func TestSampler_NilIsNoop(t *testing.T) {
	var s *Sampler
	m := s.NewMeter()
	m.Add(nil)
	m.Done(nil)
	m.ActionExited(nil)
	if _, ok := m.Close(); ok {
		t.Error("nil meter reported a value")
	}
}

func TestMeter_TickDuringTokenScanKeepsEscapedDaemon(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 5, 1)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "tok")
	src.run(12, 1, 12, 6, 300) // the daemon, never seen with a member parent
	src.tokens[12] = "tok"
	src.exit(10)
	ticked := false
	src.onToken = func() {
		if !ticked {
			ticked = true
			s.tick() // the sampler sees the empty group mid-scan
		}
	}
	m.ActionExited(envKey)
	src.onToken = nil
	s.tick()
	if got := peakOf(t, m); got != 300*mib {
		t.Errorf("peak = %d MiB, want 300 (the adopted daemon)", got/mib)
	}
}

func TestMeter_TickBeforeActionExitedKeepsEscapedDaemon(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 5, 1)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "tok")
	src.run(12, 1, 12, 6, 300)
	src.tokens[12] = "tok"
	src.exit(10)
	s.tick() // between the launcher's reap and ActionExited
	m.ActionExited(envKey)
	s.tick()
	if got := peakOf(t, m); got != 300*mib {
		t.Errorf("peak = %d MiB, want 300 (the adopted daemon)", got/mib)
	}
}

func TestMeter_StaleSnapshotDoesNotDropNewTree(t *testing.T) {
	src := newFake()
	s := newTestSampler(src)
	m := s.NewMeter()
	stale := s.snapshot() // a tick listed the processes before the task started
	src.run(10, 1, 10, 5, 2)
	m.addGroup(taskKey, 10, "")
	m.sample(stale)
	src.run(10, 1, 10, 5, 500)
	s.tick()
	if got := peakOf(t, m); got != 500*mib {
		t.Errorf("peak = %d MiB, want 500", got/mib)
	}
}

func TestMeter_StaleSnapshotKeepsAdoptedProcess(t *testing.T) {
	src := newFake()
	src.run(10, 1, 10, 5, 1)
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(envKey, 10, "tok")
	stale := s.snapshot() // listed before the daemon started
	src.run(12, 1, 12, 6, 300)
	src.tokens[12] = "tok"
	src.exit(10)
	m.ActionExited(envKey)
	m.sample(stale)
	s.tick()
	if got := peakOf(t, m); got != 300*mib {
		t.Errorf("peak = %d MiB, want 300 (the adopted daemon)", got/mib)
	}
}

func TestMeter_EmptyTreeIsNotAMeasurement(t *testing.T) {
	src := newFake()
	s := newTestSampler(src)
	m := s.NewMeter()
	m.addGroup(taskKey, 10, "") // exited before the first reading
	s.tick()
	if peak, ok := m.Close(); ok {
		t.Errorf("Close = (%d, true), want no value", peak)
	}
}

func TestMeter_AddRetainsJobOnlyWhileOpen(t *testing.T) {
	s := newTestSampler(newFake())
	m := s.NewMeter()
	open := &fakeJob{cur: mib}
	m.addJob(taskKey, open)
	m.Close()
	late := &fakeJob{cur: mib}
	m.addJob(envKey, late)
	if !open.retained || !open.closed {
		t.Errorf("job added while open: retained %v, closed %v; want both", open.retained, open.closed)
	}
	if late.retained {
		t.Error("job added after Close was retained: nothing would close it")
	}
}

func TestReusedPID_StaleRecordIsNotCounted(t *testing.T) {
	f := newFake()
	f.run(100, 1, 100, 1, 10)
	f.run(101, 100, 100, 2, 20)
	m := newTestSampler(f).NewMeter()
	m.addGroup(taskKey, 100, "")

	// PID 101 now belongs to an unrelated process with a child, while the
	// listing still carries the record of the process that exited.
	f.mem[101] = 500 * mib
	f.run(102, 101, 101, 9, 700)
	f.reused = map[int]bool{101: true}

	m.s.tick()
	if got, want := peakOf(t, m), uint64(30*mib); got != want {
		t.Errorf("peak = %d MiB, want %d", got/mib, want/mib)
	}
}

func TestJob_PartialReadStillCounts(t *testing.T) {
	j := &fakeJob{cur: 30 * mib, peak: 40 * mib, err: fmt.Errorf("process 7: %w", proctree.ErrPartial)}
	m := newTestSampler(newFake()).NewMeter()
	m.addJob(taskKey, j)
	if got, want := peakOf(t, m), uint64(40*mib); got != want {
		t.Errorf("peak = %d MiB, want %d", got/mib, want/mib)
	}
}

// listed accepts every record of a listing.
func listed(proctree.Proc) bool { return true }

func TestCurrent_IsTheLastSample(t *testing.T) {
	f := newFake()
	m := newTestSampler(f).NewMeter()
	if _, ok := m.Current(); ok {
		t.Error("Current before anything was measured reports a value")
	}
	f.run(100, 1, 100, 1, 50)
	m.addGroup(taskKey, 100, "")
	for _, mb := range []uint64{80, 20} {
		f.mem[100] = mb * mib
		m.s.tick()
		if got, ok := m.Current(); !ok || got != int64(mb*mib) {
			t.Errorf("Current = %d, %v; want %d MiB", got, ok, mb)
		}
	}
	var none *Meter
	if _, ok := none.Current(); ok {
		t.Error("Current of a nil meter reports a value")
	}
}

// fakeContainers answers one figure per directory.
type fakeContainers map[string]uint64

func (f fakeContainers) source(dir string) func(context.Context) uint64 {
	return func(context.Context) uint64 { return f[dir] }
}

func TestContainers_AreAddedToTheAttempt(t *testing.T) {
	f := newFake()
	f.run(100, 1, 100, 1, 10)
	containers := fakeContainers{"work": 200 * mib}
	s := newSampler(Config{Containers: containers.source}, f)
	m := s.NewMeter()
	m.addGroup(taskKey, 100, "")
	m.WatchContainers("work")
	s.pollContainers(context.Background())
	if got, ok := m.Current(); !ok || got != 210*mib {
		t.Errorf("Current = %d MiB, %v; want 210", got/mib, ok)
	}
	// The container goes away; the peak keeps it.
	delete(containers, "work")
	s.pollContainers(context.Background())
	s.tick()
	if got, _ := m.Current(); got != 10*mib {
		t.Errorf("Current after the container left = %d MiB, want 10", got/mib)
	}
	if got := peakOf(t, m); got != 210*mib {
		t.Errorf("peak = %d MiB, want 210", got/mib)
	}
}

func TestContainers_AloneAreAMeasurement(t *testing.T) {
	s := newSampler(Config{Containers: fakeContainers{"work": 5 * mib}.source}, newFake())
	m := s.NewMeter()
	m.WatchContainers("work")
	s.pollContainers(context.Background())
	if got := peakOf(t, m); got != 5*mib {
		t.Errorf("peak = %d MiB, want 5", got/mib)
	}
	var none *Meter
	none.WatchContainers("work")
}

func TestCurrent_DropsTreesThatHaveExited(t *testing.T) {
	f := newFake()
	f.run(100, 1, 100, 1, 10)
	containers := fakeContainers{"work": 5 * mib}
	s := newSampler(Config{Containers: containers.source}, f)
	m := s.NewMeter()
	m.addGroup(taskKey, 100, "")
	m.WatchContainers("work")
	f.exit(100)
	s.tick()
	s.pollContainers(context.Background())
	if got, _ := m.Current(); got != 5*mib {
		t.Errorf("Current = %d MiB, want the container's 5", got/mib)
	}
}

func TestContainers_HugeReadingsDoNotWrap(t *testing.T) {
	f := newFake()
	f.run(100, 1, 100, 1, 10)
	s := newSampler(Config{Containers: fakeContainers{"work": math.MaxUint64}.source}, f)
	m := s.NewMeter()
	m.addGroup(taskKey, 100, "")
	m.WatchContainers("work")
	s.pollContainers(context.Background())
	if got, _ := m.Current(); got != math.MaxInt64 {
		t.Errorf("Current = %d, want it clamped to MaxInt64", got)
	}
}

// A lister that reuses records may hold one of an earlier process with the new
// leader's PID, so adding a tree drops that record before listing.
func TestMeter_AddForgetsTheLeadersOldRecord(t *testing.T) {
	f := newFake()
	f.run(10, 1, 10, 5, 100)
	m := newTestSampler(f).NewMeter()
	m.addGroup(taskKey, 10, "")
	if !slices.Equal(f.forgotten, []int{10}) {
		t.Errorf("forgotten = %v, want [10]", f.forgotten)
	}
	m.Close()
}

// Reading a process's environment can block in the kernel, and ActionExited
// runs after the action's own timeout and cancel are over, so nothing else
// would end the wait.
func TestMeter_ActionExitedGivesUpOnABlockedRead(t *testing.T) {
	src := newFake()
	src.run(100, 1, 100, 10, 50)
	src.run(200, 1, 200, 11, 30)
	src.run(300, 1, 300, 12, 20)
	src.tokens[200], src.tokens[300] = "tok", "tok"
	s := newSampler(Config{}, src)
	s.tokenScanLimit = 50 * time.Millisecond
	m := s.NewMeter()
	defer m.Close()
	key := &proctree.Tree{}
	m.addGroup(key, 100, "tok")

	release := make(chan struct{})
	defer close(release)
	reads := 0
	src.onToken = func() {
		if reads++; reads == 2 {
			<-release
		}
	}
	done := make(chan struct{})
	go func() { m.ActionExited(key); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ActionExited waited for the blocked read")
	}
	// The process found before the blocked read is still adopted.
	src.exit(100)
	s.tick()
	if got, ok := m.Current(); !ok || got != 30*mib {
		t.Errorf("Current = %d, %v; want the adopted process's %d", got, ok, 30*mib)
	}
}

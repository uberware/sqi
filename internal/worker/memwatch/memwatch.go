// SPDX-License-Identifier: AGPL-3.0-or-later

// Package memwatch measures the peak memory of a task attempt: every process
// the attempt starts (its environments' onEnter and onExit actions, the
// processes those leave running in the background, and the task itself),
// summed, at its highest.
//
// One [Sampler] serves the whole worker. It ticks every [Interval], lists the
// machine's processes once per tick ([proctree.Lister]), and updates every
// open [Meter]; an attempt opens one meter and adds each process tree it
// starts. What a tree's memory is, per OS, is described in
// internal/worker/proctree's memory readers.
//
// On POSIX a tree is its process group, plus every process the sampler has
// seen being started by a member (by PID and start time), so a background
// daemon that leaves the group with setsid is still counted, as is everything
// it starts. When an environment action exits, [Meter.ActionExited] also
// adopts any process carrying the tree's environment token that the sampler
// never saw being started (its launcher came and went between ticks). A tree
// with no member left is dropped for good, so a later process reusing its
// group's ID is never counted; a tree with a token is kept until
// [Meter.ActionExited] has run that scan or [Meter.Done] ends it. A listing
// taken before a tree's last update is not applied to it. On Windows a tree
// is its job object plus the descendants Windows starts outside it, followed
// by parent process ID (internal/worker/proctree).
//
// A task's Docker containers are outside every tree. A meter watching a working
// directory ([Meter.WatchContainers]) adds what [Config.Containers] reads for
// it, on a loop of its own.
//
// The meter's value is its highest per-tick total, raised to any kernel-kept
// peak of a single tree: a Windows job's peak commit, or the largest lifetime
// footprint of a member on macOS. Spikes shorter than a tick are otherwise
// missed.
package memwatch

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uberware/sqi/internal/worker/proctree"
)

// Interval is how often the sampler measures.
const Interval = time.Second

// Config configures [New].
type Config struct {
	// Ticks delivers the sampling ticks. Nil means a time.Ticker on Interval.
	Ticks <-chan time.Time
	// Logger receives debug lines about trees that cannot be read and job
	// objects that cannot be closed. Nil means slog.Default.
	Logger *slog.Logger
	// Containers measures the containers a task named in its working
	// directory ([Meter.WatchContainers]). Nil means they are not measured.
	Containers ContainerSource
}

// ContainerSource returns a function reading the memory, in bytes, of the
// containers named in workDir: 0 when there are none or none could be read.
type ContainerSource func(workDir string) (read func(context.Context) (bytes uint64))

// source reads the operating system's process table.
type source interface {
	list() ([]proctree.Proc, error)
	current(p proctree.Proc) bool // false for a stale record of a reused PID
	forget(pid int)               // the next list reads pid's record afresh
	memory(pid int) (cur, lifetimePeak uint64, err error)
	token(pid int) (token string, readable bool, err error)
}

// jobReader is a Windows job object a tree is held in. Retain keeps it open
// past the tree's release, until Close.
type jobReader interface {
	JobMemory() (cur, peak uint64, err error)
	Retain()
	Close() error
}

// Sampler measures every open [Meter] on each tick. A nil *Sampler is valid:
// its meters measure nothing and report no value.
type Sampler struct {
	cfg Config
	src source

	tokenScanLimit time.Duration // how long ActionExited waits for its scan

	seq atomic.Uint64 // numbers the listings, in the order they start

	mu     sync.Mutex
	meters map[*Meter]struct{}
}

// New returns a sampler for this platform, or nil where the platform cannot
// read memory ([proctree.MemorySupported]).
func New(cfg Config) *Sampler {
	if !proctree.MemorySupported {
		return nil
	}
	return newSampler(cfg, newOSSource())
}

// tokenScanLimit is far above what reading every process's environment takes.
const tokenScanLimit = 2 * time.Second

func newSampler(cfg Config, src source) *Sampler {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Sampler{cfg: cfg, src: src, tokenScanLimit: tokenScanLimit, meters: map[*Meter]struct{}{}}
}

// Run samples on every tick until ctx ends.
func (s *Sampler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	if s.cfg.Containers != nil {
		var wg sync.WaitGroup
		defer wg.Wait()
		// Its own loop: a slow daemon must not stall the sampling of processes.
		wg.Go(func() { s.runContainers(ctx) })
	}
	ticks := s.cfg.Ticks
	if ticks == nil {
		t := time.NewTicker(Interval)
		defer t.Stop()
		ticks = t.C
	}
	every(ctx, ticks, s.tick)
}

// every calls f on each tick until ctx ends.
func every(ctx context.Context, ticks <-chan time.Time, f func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			f()
		}
	}
}

// runContainers reads the containers of every open meter each [Interval].
func (s *Sampler) runContainers(ctx context.Context) {
	t := time.NewTicker(Interval)
	defer t.Stop()
	every(ctx, t.C, func() { s.pollContainers(ctx) })
}

func (s *Sampler) pollContainers(ctx context.Context) {
	for _, m := range s.openMeters() {
		m.mu.Lock()
		read := m.readContainers
		m.mu.Unlock()
		if read == nil {
			continue
		}
		m.setContainers(read(ctx))
	}
}

func (s *Sampler) openMeters() []*Meter {
	s.mu.Lock()
	defer s.mu.Unlock()
	meters := make([]*Meter, 0, len(s.meters))
	for m := range s.meters {
		meters = append(meters, m)
	}
	return meters
}

// tick lists the processes once and samples every open meter.
func (s *Sampler) tick() {
	meters := s.openMeters()
	if len(meters) == 0 {
		return
	}
	snap := s.snapshot()
	for _, m := range meters {
		m.sample(snap)
	}
}

// snapshot is one listing of the process table, shared by every meter in a
// tick. A failed listing leaves ok false; job trees are read regardless.
type snapshot struct {
	seq   uint64
	procs []proctree.Proc
	ok    bool
	idx   *procIndex // built on first use
}

func (s *Sampler) snapshot() *snapshot {
	seq := s.seq.Add(1)
	procs, err := s.src.list()
	return &snapshot{seq: seq, procs: procs, ok: err == nil}
}

func (snap *snapshot) index() *procIndex {
	if snap.idx == nil {
		snap.idx = newProcIndex(snap.procs)
	}
	return snap.idx
}

// procIndex is a process table indexed for [members].
type procIndex struct {
	byPID    map[int]proctree.Proc
	byGroup  map[int][]proctree.Proc
	byParent map[int][]proctree.Proc
}

func newProcIndex(table []proctree.Proc) *procIndex {
	idx := &procIndex{
		byPID:    make(map[int]proctree.Proc, len(table)),
		byGroup:  map[int][]proctree.Proc{},
		byParent: map[int][]proctree.Proc{},
	}
	for _, p := range table {
		idx.byPID[p.PID] = p
		idx.byGroup[p.PGID] = append(idx.byGroup[p.PGID], p)
		idx.byParent[p.PPID] = append(idx.byParent[p.PPID], p)
	}
	return idx
}

// NewMeter opens a meter for one attempt. The caller must Close it.
func (s *Sampler) NewMeter() *Meter {
	if s == nil {
		return nil
	}
	m := &Meter{s: s, trees: map[*proctree.Tree]*tree{}}
	s.mu.Lock()
	s.meters[m] = struct{}{}
	s.mu.Unlock()
	return m
}

// Meter accumulates one attempt's peak. A nil *Meter is valid and measures
// nothing.
type Meter struct {
	s *Sampler

	mu    sync.Mutex
	trees map[*proctree.Tree]*tree
	// treeTotal and containers are the two parts of the current total, read on
	// separate loops.
	treeTotal  uint64
	containers uint64
	// readContainers reads the containers the task names; nil for none. Only
	// the containers loop calls it.
	readContainers func(context.Context) uint64
	peak           uint64
	floor          uint64
	measured       bool
	closed         bool
}

// tree is one process tree in a meter: a process group on POSIX, a job object
// (job set) on Windows.
type tree struct {
	leader      int
	leaderStart uint64
	token       string
	known       map[procKey]bool
	job         jobReader

	// seen is the latest listing applied to the tree's membership; an
	// older one, taken before the tree was added or adopted a process, is
	// not applied.
	seen uint64
	// scanPending keeps a tree with a token while it is empty, until
	// [Meter.ActionExited] has looked for the processes it left.
	scanPending bool
	done        bool // no longer sampled ([Meter.Done], or found empty)
	warned      bool // a read failure has been logged
}

// procKey identifies a process across PID reuse.
type procKey struct {
	pid   int
	start uint64
}

func (m *Meter) addGroup(key *proctree.Tree, leader int, token string) {
	m.s.src.forget(leader)
	m.add(key, &tree{leader: leader, token: token, known: map[procKey]bool{}, scanPending: token != ""})
}

func (m *Meter) addJob(key *proctree.Tree, job jobReader) {
	m.add(key, &tree{job: job})
}

func (m *Meter) add(key *proctree.Tree, t *tree) {
	if m.isClosed() {
		return
	}
	snap := m.s.snapshot()
	t.seen = snap.seq
	if t.job == nil && snap.ok {
		if p, ok := snap.index().byPID[t.leader]; ok {
			t.leaderStart = p.Start
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if t.job != nil {
		t.job.Retain()
	}
	m.trees[key] = t
	m.sampleLocked(snap)
}

func (m *Meter) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// Done takes a last reading of tree t (on Windows, its job's peak) and stops
// measuring it. The executor calls it before it releases the task's tree.
func (m *Meter) Done(t *proctree.Tree) {
	if m == nil || t == nil {
		return
	}
	m.mu.Lock()
	tr := m.trees[t]
	live := tr != nil && !tr.done
	m.mu.Unlock()
	if !live {
		return
	}
	snap := m.s.snapshot()
	m.mu.Lock()
	defer m.mu.Unlock()
	if tr.done || m.closed {
		return
	}
	m.sampleLocked(snap)
	tr.done = true
}

// ActionExited is called when the first process of an environment action's
// tree t has exited. The tree stays measured, for the background processes it
// left running (on Windows its job stays open, see [Meter.Add]), and on POSIX
// any process started since the tree's leader that carries the tree's token
// and is not yet a member is adopted. Reading a process's environment can block
// in the kernel, so the search is given up after the sampler's tokenScanLimit,
// with the processes found by then.
func (m *Meter) ActionExited(t *proctree.Tree) {
	if m == nil || t == nil {
		return
	}
	m.mu.Lock()
	tr := m.trees[t]
	if tr == nil || tr.job != nil || tr.token == "" || tr.done {
		m.mu.Unlock()
		return
	}
	leaderStart, known := tr.leaderStart, maps.Clone(tr.known)
	m.mu.Unlock()

	snap := m.s.snapshot()
	adopt := m.tokenScan(snap, tr.leader, leaderStart, tr.token, known)
	m.mu.Lock()
	defer m.mu.Unlock()
	tr.scanPending = false
	if tr.done || m.closed || !snap.ok {
		return
	}
	for k := range adopt {
		tr.known[k] = true
	}
	tr.seen = max(tr.seen, snap.seq)
}

// tokenScan returns the members of the tree led by leader in snap, plus every
// process started since leaderStart that carries token.
func (m *Meter) tokenScan(snap *snapshot, leader int, leaderStart uint64, token string, known map[procKey]bool) map[procKey]bool {
	if !snap.ok {
		return nil
	}
	set := members(snap.index(), leader, known, m.s.src.current)
	var unknown []procKey
	for _, p := range snap.procs {
		if k := (procKey{p.PID, p.Start}); !set[k] && p.Start >= leaderStart {
			unknown = append(unknown, k)
		}
	}

	// The reads run on their own goroutine, which outlives this call while one
	// is blocked, and stops after it.
	found := make(chan procKey, len(unknown))
	ctx, cancel := context.WithTimeout(context.Background(), m.s.tokenScanLimit)
	defer cancel()
	go func() {
		defer close(found)
		for _, k := range unknown {
			if ctx.Err() != nil {
				return
			}
			if tok, readable, err := m.s.src.token(k.pid); err == nil && readable && tok == token {
				found <- k
			}
		}
	}()
	for {
		select {
		case k, more := <-found:
			if !more {
				return set
			}
			set[k] = true
		case <-ctx.Done():
			m.s.cfg.Logger.WarnContext(context.Background(), "memwatch: gave up looking for an environment action's background processes; their memory may not be counted",
				slog.Int("pid", leader), slog.Duration("waited", m.s.tokenScanLimit))
			return set
		}
	}
}

func (m *Meter) sample(snap *snapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sampleLocked(snap)
}

// sampleLocked adds up the meter's live trees in snap and raises the peak.
func (m *Meter) sampleLocked(snap *snapshot) {
	if m.closed {
		return
	}
	var total uint64
	readAny := false
	for _, t := range m.trees {
		if t.done {
			continue
		}
		cur, floor, ok := m.readTree(t, snap)
		m.floor = max(m.floor, floor)
		if ok {
			total += cur
			readAny = true
		}
	}
	switch {
	case readAny:
		m.treeTotal = total
		m.recordLocked()
	case !m.anyLiveLocked():
		m.treeTotal = 0
	}
}

func (m *Meter) anyLiveLocked() bool {
	for _, t := range m.trees {
		if !t.done {
			return true
		}
	}
	return false
}

// recordLocked takes the sum of the two parts as the meter's current total.
func (m *Meter) recordLocked() {
	m.measured = true
	m.peak = max(m.peak, m.totalLocked())
}

// totalLocked adds the two parts, clamped to what an int64 holds: a daemon's
// figure is not trusted to be a sane one.
func (m *Meter) totalLocked() uint64 {
	tree := min(m.treeTotal, math.MaxInt64)
	return tree + min(m.containers, math.MaxInt64-tree)
}

// WatchContainers measures the containers the task names in workDir, beside
// its process trees ([Config.Containers]).
func (m *Meter) WatchContainers(workDir string) {
	if m == nil || m.s.cfg.Containers == nil {
		return
	}
	read := m.s.cfg.Containers(workDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readContainers = read
}

// setContainers records the containers' memory as last read.
func (m *Meter) setContainers(bytes uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || (bytes == 0 && m.containers == 0) {
		return
	}
	m.containers = bytes
	m.recordLocked()
}

// readTree returns tree t's memory in snap and its kernel-kept floor; ok is
// false when it could not be read this tick.
func (m *Meter) readTree(t *tree, snap *snapshot) (cur, floor uint64, ok bool) {
	if t.job != nil {
		c, p, err := t.job.JobMemory()
		if err != nil {
			m.warnOnce(t, err)
			if !errors.Is(err, proctree.ErrPartial) {
				return 0, 0, false
			}
		}
		return c, p, true
	}
	if !snap.ok || snap.seq < t.seen {
		return 0, 0, false
	}
	t.seen = snap.seq
	set := members(snap.index(), t.leader, t.known, m.s.src.current)
	if len(set) == 0 {
		if !t.scanPending {
			t.done = true // empty: dropped for good
			t.known = nil
		}
		return 0, 0, false
	}
	t.known = set
	for k := range set {
		c, p, err := m.s.src.memory(k.pid)
		if err != nil {
			m.warnOnce(t, err)
			continue
		}
		cur += c
		floor = max(floor, p)
		ok = true
	}
	return cur, floor, ok
}

func (m *Meter) warnOnce(t *tree, err error) {
	if t.warned {
		return
	}
	t.warned = true
	m.s.cfg.Logger.DebugContext(context.Background(), "memwatch: cannot read a process tree's memory", slog.Int("leader", t.leader), slog.Any("error", err))
}

// members returns the processes of idx that belong to the tree led by leader:
// its process group, the processes in known, and every descendant of either.
// A record current refuses is neither a member nor a parent.
func members(idx *procIndex, leader int, known map[procKey]bool, current func(proctree.Proc) bool) map[procKey]bool {
	set := map[procKey]bool{}
	var queue []proctree.Proc
	visit := func(p proctree.Proc) {
		if k := (procKey{p.PID, p.Start}); !set[k] && current(p) {
			set[k] = true
			queue = append(queue, p)
		}
	}
	for _, p := range idx.byGroup[leader] {
		visit(p)
	}
	for k := range known {
		if p, ok := idx.byPID[k.pid]; ok && p.Start == k.start {
			visit(p)
		}
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, child := range idx.byParent[p.PID] {
			visit(child)
		}
	}
	return set
}

// Current returns what the last readings add up to, in bytes. ok is false when
// nothing has been measured.
func (m *Meter) Current() (bytes int64, ok bool) {
	if m == nil {
		return 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(m.totalLocked()), m.measured //nolint:gosec // G115: clamped
}

// Close takes a last reading, closes any job objects the meter held, stops
// sampling, and returns the meter's peak in bytes. ok is false when nothing was
// ever measured. Later calls return the same.
func (m *Meter) Close() (peak int64, ok bool) {
	if m == nil {
		return 0, false
	}
	if !m.isClosed() {
		snap := m.s.snapshot()
		m.mu.Lock()
		if !m.closed {
			m.sampleLocked(snap)
			m.closeLocked()
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return int64(min(max(m.peak, m.floor), math.MaxInt64)), m.measured
}

func (m *Meter) closeLocked() {
	m.closed = true
	for _, t := range m.trees {
		if t.job != nil {
			if err := t.job.Close(); err != nil {
				m.s.cfg.Logger.DebugContext(context.Background(), "memwatch: close job object", slog.Any("error", err))
			}
		}
	}
	m.trees = nil
	m.s.mu.Lock()
	delete(m.s.meters, m)
	m.s.mu.Unlock()
}

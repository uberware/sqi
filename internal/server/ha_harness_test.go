// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/bus"
	"github.com/uberware/sqi/internal/config"
	"github.com/uberware/sqi/internal/diag"
	"github.com/uberware/sqi/internal/discovery"
	"github.com/uberware/sqi/internal/scheduler"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/backend"
	"github.com/uberware/sqi/internal/store/fake"
)

// recorder keeps the order in which the first occurrence of each named event
// happened, across the store, the broker and the discovery responder.
type recorder struct {
	mu     sync.Mutex
	events []string
	counts map[string]int
}

func newRecorder() *recorder { return &recorder{counts: map[string]int{}} }

func (r *recorder) add(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counts[name] == 0 {
		r.events = append(r.events, name)
	}
	r.counts[name]++
}

func (r *recorder) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[name]
}

// order returns the first-occurrence order of the named events, dropping the
// others.
func (r *recorder) order(names ...string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, e := range r.events {
		if slices.Contains(names, e) {
			out = append(out, e)
		}
	}
	return out
}

// syncBuffer is a log sink safe to read while the server writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// haStore is the fake store recording the calls that mark each step of a
// server's life, with the leadership epoch the context carried.
type haStore struct {
	*fake.Store

	rec *recorder

	mu        sync.Mutex
	epochs    map[string]int64 // event → the epoch on its context, -1 for none
	pingErr   error
	leaseWait time.Duration // added to every GetLeadership
}

func newHAStore(rec *recorder) *haStore {
	return &haStore{Store: fake.New(), rec: rec, epochs: map[string]int64{}}
}

func (s *haStore) Ping(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pingErr
}

func (s *haStore) GetLeadership(ctx context.Context) (store.Lease, error) {
	s.mu.Lock()
	wait := s.leaseWait
	s.mu.Unlock()
	if wait > 0 {
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return store.Lease{}, ctx.Err()
		}
	}
	return s.Store.GetLeadership(ctx)
}

// slowLeaseReads delays every GetLeadership by d.
func (s *haStore) slowLeaseReads(d time.Duration) {
	s.mu.Lock()
	s.leaseWait = d
	s.mu.Unlock()
}

// failPing makes the store's Ping, and so its readiness check, return err.
func (s *haStore) failPing(err error) {
	s.mu.Lock()
	s.pingErr = err
	s.mu.Unlock()
}

func (s *haStore) note(ctx context.Context, event string) {
	epoch, ok := store.LeaderEpoch(ctx)
	if !ok {
		epoch = -1
	}
	s.mu.Lock()
	if _, seen := s.epochs[event]; !seen {
		s.epochs[event] = epoch
	}
	s.mu.Unlock()
	s.rec.add(event)
}

// epochAt is the epoch the first call of event carried, -1 for none.
func (s *haStore) epochAt(event string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.epochs[event]; ok {
		return e
	}
	return -2
}

func (s *haStore) AcquireLeadership(ctx context.Context, holder string, ttl time.Duration) (int64, bool, error) {
	s.note(ctx, "AcquireAttempt")
	epoch, ok, err := s.Store.AcquireLeadership(ctx, holder, ttl)
	if ok {
		s.note(ctx, "Acquire")
	}
	return epoch, ok, err
}

func (s *haStore) ReleaseLeadership(ctx context.Context, holder string, epoch int64) error {
	s.note(ctx, "Release")
	return s.Store.ReleaseLeadership(ctx, holder, epoch)
}

func (s *haStore) UpsertServerMember(ctx context.Context, m store.ServerMember) error {
	s.note(ctx, "UpsertServerMember")
	return s.Store.UpsertServerMember(ctx, m)
}

func (s *haStore) GetBrokerIdentity(ctx context.Context) (string, error) {
	s.note(ctx, "reconcileBrokerLayout")
	return s.Store.GetBrokerIdentity(ctx)
}

func (s *haStore) ListFarms(ctx context.Context) ([]store.Farm, error) {
	s.note(ctx, "seedDefaults")
	return s.Store.ListFarms(ctx)
}

func (s *haStore) CountUsers(ctx context.Context) (int, error) {
	s.note(ctx, "bootstrapAdmin")
	return s.Store.CountUsers(ctx)
}

func (s *haStore) ListStuckSteps(ctx context.Context) ([]store.Step, error) {
	s.note(ctx, "scheduler.Run")
	return s.Store.ListStuckSteps(ctx)
}

func (s *haStore) DeleteExpiredSessions(ctx context.Context, now time.Time) (int, error) {
	s.note(ctx, "session sweeper")
	return s.Store.DeleteExpiredSessions(ctx, now)
}

func (s *haStore) DeleteServerMembersUnseenFor(ctx context.Context, d time.Duration) (int, error) {
	s.note(ctx, "prune members")
	return s.Store.DeleteServerMembersUnseenFor(ctx, d)
}

// fakeHABroker is an HA broker over a real embedded broker: the embedded
// broker carries the bus traffic, and the HA calls are recorded and steered
// by the test.
type fakeHABroker struct {
	bus.Broker

	emb *bus.Embedded
	rec *recorder

	mu       sync.Mutex
	up       bool
	upSince  time.Time
	readyErr error
	checked  chan struct{}
	takeErr  error
	takeWait time.Duration // how long TakeLeadership takes
	opts     bus.GuardOptions
	callout  []bool
	identity string
	leading  bool  // TakeLeadership has succeeded
	guardErr error // what the leader's guard reports from Healthy
}

func newFakeHABroker(emb *bus.Embedded, rec *recorder, up bool) *fakeHABroker {
	b := &fakeHABroker{Broker: emb, emb: emb, rec: rec, checked: make(chan struct{}), readyErr: bus.ErrStandbyUnchecked}
	if up {
		b.up, b.upSince, b.readyErr = true, time.Now().UTC(), nil
		close(b.checked)
	}
	return b
}

func (b *fakeHABroker) StartStandby(ctx context.Context, opts bus.GuardOptions) error {
	b.rec.add("StartStandby")
	b.mu.Lock()
	b.opts = opts
	b.mu.Unlock()
	return b.Start(ctx)
}

func (b *fakeHABroker) StandbyReady() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readyErr
}

func (b *fakeHABroker) StandbyChecked() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checked
}

func (b *fakeHABroker) TakeLeadership(ctx context.Context, opts bus.GuardOptions) error {
	b.rec.add("TakeLeadership")
	b.mu.Lock()
	wait := b.takeWait
	b.opts = opts
	b.mu.Unlock()
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.leading = b.takeErr == nil
	return b.takeErr
}

func (b *fakeHABroker) Connected() (bool, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.up {
		return false, time.Time{}
	}
	return true, b.upSince
}

func (b *fakeHABroker) SetCalloutActive(active bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.callout = append(b.callout, active)
}

// Check is [bus.Remote.Check]: the data connection, then on a standby its
// checks, and on a leader its guard.
func (b *fakeHABroker) Check(ctx context.Context) error {
	if up, _ := b.Connected(); !up {
		return errors.New("bus: not connected")
	}
	b.mu.Lock()
	leading, readyErr, guardErr := b.leading, b.readyErr, b.guardErr
	b.mu.Unlock()
	if !leading && readyErr != nil {
		return readyErr
	}
	if leading && guardErr != nil {
		return guardErr
	}
	return b.Broker.Check(ctx)
}

// holdChecks makes the broker connected with its standby checks still
// pending, until [fakeHABroker.passChecks].
func (b *fakeHABroker) holdChecks() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readyErr, b.checked = bus.ErrStandbyUnchecked, make(chan struct{})
}

// passChecks completes the standby checks that holdChecks left pending.
func (b *fakeHABroker) passChecks() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.readyErr = nil
	close(b.checked)
}

// failGuard makes a leader's guard report err from Healthy; nil restores it.
func (b *fakeHABroker) failGuard(err error) {
	b.mu.Lock()
	b.guardErr = err
	b.mu.Unlock()
}

func (b *fakeHABroker) Identity() string {
	b.mu.Lock()
	id := b.identity
	b.mu.Unlock()
	if id != "" {
		return id
	}
	return b.Broker.Identity()
}

// bringUp reports the broker connected and checked.
func (b *fakeHABroker) bringUp() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.up, b.upSince, b.readyErr = true, time.Now().UTC(), nil
	close(b.checked)
}

// setUp reports the broker connected or not, without touching its checks.
func (b *fakeHABroker) setUp(up bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.up = up
	if up {
		b.upSince = time.Now().UTC()
	}
}

// loseGuard plays another server taking the account's guard.
func (b *fakeHABroker) loseGuard(err error) {
	b.mu.Lock()
	onLost := b.opts.OnLost
	b.mu.Unlock()
	onLost(err)
}

func (b *fakeHABroker) calloutStates() []bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.callout)
}

// fakeResponder stands in for the mDNS responder.
type fakeResponder struct {
	rec      *recorder
	srv      *Server
	onStart  func() // run inside Start, on the server's goroutine
	mu       sync.Mutex
	leaderAt bool // whether the server reported itself leader at Start
	stopped  bool
}

func (r *fakeResponder) Start(context.Context) error {
	leader := r.srv.ha != nil && r.srv.ha.role.isLeader()
	r.mu.Lock()
	r.leaderAt = leader
	r.mu.Unlock()
	r.rec.add("discovery.Start")
	if r.onStart != nil {
		r.onStart()
	}
	return nil
}

func (r *fakeResponder) Shutdown() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.rec.add("discovery.Shutdown")
}

// haHarness is one HA server under test, run on a fake store and an embedded
// broker behind a fake HA broker.
type haHarness struct {
	t      *testing.T
	srv    *Server
	st     *haStore
	br     *fakeHABroker
	disc   *fakeResponder
	rec    *recorder
	logs   *syncBuffer
	opts   []backend.Options
	optsMu sync.Mutex
	done   chan error
	cancel context.CancelFunc
	result error
	ended  bool
}

type haSetup struct {
	brokerDown bool
	diagBuf    *diag.Buffer
	ha         bool
	mutateCfg  func(*Config)
	seed       func(*haStore)
	mutateBr   func(*fakeHABroker)
	// onDiscoveryStart runs inside the mDNS responder's Start.
	onDiscoveryStart func(*Server)
}

// haConfig is a server configuration for the harness: HA on unless disabled,
// a fake-store-backed "postgres", an embedded broker on a port it picks.
// startHarness sets HTTPAddr.
func haConfig(t *testing.T, haOn bool) Config {
	t.Helper()
	tmp := t.TempDir()
	cfg := Config{
		NATS: config.NATSConfig{Embedded: config.NATSEmbeddedConfig{
			// -1 is nats-server's RANDOM_PORT: the broker binds a port the
			// OS picks, so no other process can take it first. Tests reach
			// the broker through its ClientURL.
			Addr: "127.0.0.1:-1", DataDir: filepath.Join(tmp, "nats"), MaxStoreMB: 64,
		}},
		Scheduler:        scheduler.DefaultConfig(),
		DisableRateLimit: true,
		SeedDefaults:     true,
	}
	if haOn {
		cfg.StoreDriver = backend.DriverPostgres
		cfg.DiscoveryEnabled = true
		cfg.HA = config.HAConfig{Enabled: true, LeaseTTL: 3 * time.Second, InstanceName: "self"}
	} else {
		cfg.SQLitePath = filepath.Join(tmp, "test.db")
		cfg.CheckpointInterval = time.Minute
	}
	return cfg
}

func startHarness(t *testing.T, setup haSetup) *haHarness {
	t.Helper()
	rec := newRecorder()
	h := &haHarness{t: t, st: newHAStore(rec), rec: rec, logs: &syncBuffer{}, done: make(chan error, 1)}
	if setup.seed != nil {
		setup.seed(h.st)
	}
	httpLn := listenHTTPLoopback(t)
	cfg := haConfig(t, setup.ha)
	cfg.HTTPAddr = httpLn.Addr().String()
	if setup.mutateCfg != nil {
		setup.mutateCfg(&cfg)
	}
	logger := slog.New(slog.NewTextHandler(io.MultiWriter(h.logs), &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.srv = New(cfg, logger, setup.diagBuf)
	h.srv.openBackend = func(_ context.Context, o backend.Options) (backend.Backend, error) {
		h.optsMu.Lock()
		h.opts = append(h.opts, o)
		h.optsMu.Unlock()
		return h.st, nil
	}
	h.disc = &fakeResponder{rec: rec, srv: h.srv}
	if setup.onDiscoveryStart != nil {
		h.disc.onStart = func() { setup.onDiscoveryStart(h.srv) }
	}
	h.srv.newResponder = func(discovery.Config, *slog.Logger) (responder, error) { return h.disc, nil }
	h.srv.listenHTTP = handOver(httpLn)
	if setup.ha {
		brokerReady := make(chan *fakeHABroker, 1)
		h.srv.wrapBroker = func(b bus.Broker) bus.Broker {
			emb, ok := b.(*bus.Embedded)
			if !ok {
				t.Errorf("broker is %T, want *bus.Embedded", b)
				return b
			}
			fb := newFakeHABroker(emb, rec, !setup.brokerDown)
			if setup.mutateBr != nil {
				setup.mutateBr(fb)
			}
			brokerReady <- fb
			return fb
		}
		defer func() {
			select {
			case h.br = <-brokerReady:
			case <-time.After(30 * time.Second):
				t.Fatal("the HA broker was never built")
			}
		}()
	}

	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() { h.done <- h.srv.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		h.await(45 * time.Second)
	})
	return h
}

// wait returns Run's result, failing the test if it does not end in time.
func (h *haHarness) wait(d time.Duration) error {
	h.t.Helper()
	h.await(d)
	return h.result
}

// await waits for Run to return and keeps its result.
func (h *haHarness) await(d time.Duration) {
	h.t.Helper()
	if h.ended {
		return
	}
	select {
	case h.result = <-h.done:
		h.ended = true
	case <-time.After(d):
		h.t.Fatalf("Run did not return within %v", d)
	}
}

// stopped reports whether Run has returned, keeping its result.
func (h *haHarness) stopped() bool {
	if h.ended {
		return true
	}
	select {
	case h.result = <-h.done:
		h.ended = true
		return true
	default:
		return false
	}
}

// waitFor polls cond until it holds or d passes. It fails at once, with Run's
// error, when the server stops first, and prints the end of the server's log
// either way: a server that failed to start would otherwise read as a plain
// timeout. state, when given, describes what was last seen.
func (h *haHarness) waitFor(d time.Duration, what string, cond func() bool, state ...func() string) {
	h.t.Helper()
	seen := func() string {
		if len(state) == 0 {
			return ""
		}
		return "; last seen: " + state[0]()
	}
	deadline := time.Now().Add(d)
	for !cond() {
		if h.stopped() && !cond() {
			h.t.Fatalf("waiting for %s: the server stopped first, Run = %v%s\n%s", what, h.result, seen(), h.logTail())
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out after %v waiting for %s%s\n%s", d, what, seen(), h.logTail())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// logTail is the end of the server's log, for a failure message.
func (h *haHarness) logTail() string {
	const keep = 40
	lines := strings.Split(strings.TrimRight(h.logs.String(), "\n"), "\n")
	if len(lines) > keep {
		lines = lines[len(lines)-keep:]
	}
	return "server log (last lines):\n" + strings.Join(lines, "\n")
}

// listenHTTPLoopback binds a loopback listener for the server's HTTP API.
// The harness binds it and hands it over (see handOver) rather than releasing
// a free port for the server to bind: between the two, a test in another
// package's process could take the port, and the server would never start.
func listenHTTPLoopback(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the HTTP API: %v", err)
	}
	// Run's shutdown closes it once handed over; this covers a server that
	// never got that far.
	t.Cleanup(func() { ln.Close() })
	return ln
}

// handOver is a Server.listenHTTP that returns ln for its own address, once,
// and listens normally otherwise.
func handOver(ln net.Listener) func(context.Context, string) (net.Listener, error) {
	var handed atomic.Bool
	return func(ctx context.Context, addr string) (net.Listener, error) {
		if addr == ln.Addr().String() && handed.CompareAndSwap(false, true) {
			return ln, nil
		}
		var lc net.ListenConfig
		return lc.Listen(ctx, "tcp", addr)
	}
}

// waitLeader waits until the server has promoted itself.
func (h *haHarness) waitLeader() {
	h.t.Helper()
	h.waitFor(30*time.Second, "promotion", func() bool {
		return h.rec.count("StartStandby") > 0 && h.srv.ha.role.isLeader()
	})
}

// get fetches path from the server's HTTP listener. A request that gets no
// whole answer within getTimeout is given up, like one refused (code 0), so a
// listener that accepts and never answers cannot outlast a wait's deadline.
func (h *haHarness) get(path string) (int, http.Header, string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), getTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+h.srv.cfg.HTTPAddr+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err.Error()
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err.Error()
	}
	return resp.StatusCode, resp.Header, strings.TrimSpace(string(body))
}

// getTimeout bounds one harness request. It is well above /readyz's own
// 5 s budget for its checkers, so a hung checker answers 503 rather than
// reading as no answer, and well below a wait's 30 s.
const getTimeout = 12 * time.Second

// waitHTTP waits until path answers want.
func (h *haHarness) waitHTTP(path string, want int) string {
	h.t.Helper()
	var code int
	var body string
	h.waitFor(30*time.Second, fmt.Sprintf("%s answering %d", path, want), func() bool {
		code, _, body = h.get(path)
		return code == want
	}, func() string { return fmt.Sprintf("%d %s", code, body) })
	return body
}

// holdLease makes another member hold the lease, so the server under test
// stays a standby.
func holdLease(t *testing.T, st *haStore, name, version string) {
	t.Helper()
	ctx := context.Background()
	if err := st.Store.UpsertServerMember(ctx, store.ServerMember{
		InstanceID: "other-instance", Name: name, Host: "elsewhere", Version: version,
		GrantsFingerprint: bus.GrantsFingerprint(), StartedAt: time.Now().UTC(), BrokerOK: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.Store.AcquireLeadership(ctx, "other-instance", time.Hour); err != nil || !ok {
		t.Fatalf("hold the lease: ok %v, %v", ok, err)
	}
}

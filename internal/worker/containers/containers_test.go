// SPDX-License-Identifier: AGPL-3.0-or-later

package containers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/fsutil/fsutiltest"
)

var (
	idA = strings.Repeat("a", 64)
	idB = strings.Repeat("b", 64)
	idC = strings.Repeat("c", 64)
)

// daemon is a fake Docker daemon: it answers stats for the containers in
// stats, by ID, with that memory_stats object, and inspects, kills and removes
// the containers in live.
type daemon struct {
	stats map[string]string
	calls atomic.Int32

	mu      sync.Mutex
	live    map[string]container
	stopped []string // "kill <id>" and "remove <id>", in order
}

// container is one container of the fake daemon: its state and the ID file
// path `docker run --cidfile` gave it.
type container struct {
	status  string
	cidFile string
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.calls.Add(1)
	id, verb, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/containers/"), "/")
	if verb == "stats" {
		body, ok := d.stats[id]
		if !ok || r.URL.Query().Get("one-shot") != "true" || r.URL.Query().Get("stream") != "false" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"memory_stats":%s}`, body)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	c, ok := d.live[id]
	switch {
	case !ok:
		http.NotFound(w, r)
	case r.Method == http.MethodGet && verb == "json":
		//nolint:errcheck // a fake daemon's answer
		json.NewEncoder(w).Encode(map[string]any{
			"State":      map[string]any{"Status": c.status},
			"HostConfig": map[string]any{"ContainerIDFile": c.cidFile},
		})
	case r.Method == http.MethodPost && verb == "kill":
		d.stopped = append(d.stopped, "kill "+id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && verb == "" && r.URL.Query().Get("force") == "true":
		d.stopped = append(d.stopped, "remove "+id)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (d *daemon) stops() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.stopped)
}

func newTestClient(t *testing.T, d *daemon) *Client {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		return func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		}, nil
	})
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMemory_SumsTheContainersNamedInTheDirectory(t *testing.T) {
	d := &daemon{stats: map[string]string{
		idA: `{"usage":900,"stats":{"anon":100}}`, // cgroup v2
		idB: `{"stats":{"total_rss":20,"rss":1}}`, // cgroup v1
		idC: `{"commitbytes":3}`,                  // Windows containers
	}}
	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	write(t, dir, "sqi-2.cid", idB+"\n")
	write(t, dir, "sqi-3.cid", idC)
	write(t, dir, "other.cid", strings.Repeat("d", 64))

	if got := newTestClient(t, d).Measure(dir)(context.Background()); got != 123 {
		t.Errorf("Memory = %d, want 123", got)
	}
	if n := d.calls.Load(); n != 3 {
		t.Errorf("daemon calls = %d, want 3", n)
	}
}

func TestMemory_IgnoresFilesThatAreNotAContainerID(t *testing.T) {
	d := &daemon{stats: map[string]string{idA: `{"stats":{"anon":100}}`}}
	dir := t.TempDir()
	write(t, dir, "sqi-short.cid", "abc")
	write(t, dir, "sqi-path.cid", "../../images/json?"+idA[:46])
	write(t, dir, "sqi-huge.cid", idA+strings.Repeat(" ", 4096))
	write(t, dir, "sqi-upper.cid", strings.ToUpper(idA))
	if err := os.Mkdir(filepath.Join(dir, "sqi-dir.cid"), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "id")
	write(t, filepath.Dir(outside), "id", idA)
	if err := os.Symlink(outside, filepath.Join(dir, "sqi-link.cid")); err != nil {
		t.Logf("no symlinks here: %v", err)
	}

	if got := newTestClient(t, d).Measure(dir)(context.Background()); got != 0 {
		t.Errorf("Memory = %d, want nothing", got)
	}
	if n := d.calls.Load(); n != 0 {
		t.Errorf("daemon calls = %d, want none", n)
	}
}

func TestMemory_GoneContainerAndUnreachableDaemonCountNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	if got := newTestClient(t, &daemon{}).Measure(dir)(context.Background()); got != 0 {
		t.Errorf("gone container: Memory = %d", got)
	}
	r := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		return func(context.Context) (net.Conn, error) { return nil, os.ErrNotExist }, nil
	})
	if got := r.Measure(dir)(context.Background()); got != 0 {
		t.Errorf("no daemon: Memory = %d", got)
	}
	if got := r.Measure(filepath.Join(dir, "removed"))(context.Background()); got != 0 {
		t.Errorf("removed directory: Memory = %d", got)
	}
}

func TestDialer_OnlyLocalEndpoints(t *testing.T) {
	for _, host := range []string{"npipe:////server/pipe/docker_engine", "tcp://10.0.0.1:2375", "ssh://user@host", "https://host", "", "docker.sock"} {
		if _, err := dialerFor(host); err == nil {
			t.Errorf("dialerFor(%q) succeeded, want refused", host)
		}
	}
	if _, err := dialerFor("unix:///var/run/docker.sock"); err != nil {
		t.Errorf("dialerFor(unix) = %v", err)
	}
}

func TestWorkerEndpoint_PrefersDockerHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///tmp/x.sock")
	if got, err := workerHost(context.Background()); err != nil || got != "unix:///tmp/x.sock" {
		t.Errorf("workerHost = %q, %v", got, err)
	}
}

func TestMemory_AFailedResolveIsNotRepeatedAtOnce(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	var resolves int
	r := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		resolves++
		return dialerFor("tcp://10.0.0.1:2375")
	})
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }
	for range 3 {
		r.Measure(dir)(context.Background())
	}
	if resolves != 1 {
		t.Errorf("resolves = %d within the retry interval, want 1", resolves)
	}
	now = now.Add(resolveRetry)
	r.Measure(dir)(context.Background())
	if resolves != 2 {
		t.Errorf("resolves = %d after the retry interval, want 2", resolves)
	}
}

func TestWorkerHost_AFailingCLIIsNotTheDefaultDaemon(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if got, err := workerHost(context.Background()); err != nil || got != defaultHost {
		t.Errorf("no docker CLI: workerHost = %q, %v; want the default", got, err)
	}
	if runtime.GOOS == "windows" {
		return // the failing stand-in below is a shell script
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := workerHost(context.Background()); err == nil {
		t.Errorf("failing docker CLI: workerHost = %q, want an error", got)
	}
}

// readID guards itself: a task can swap a file after it was listed.
func TestReadID_RefusesALink(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "id", idA)
	link := filepath.Join(dir, "sqi-link.cid")
	fsutiltest.SymlinkOrSkip(t, link, filepath.Join(dir, "id"))
	if got := readID(link); got != "" {
		t.Errorf("readID(link) = %q, want nothing", got)
	}
}

// named writes dir's ID file name for container id and returns the path the
// docker CLI would record on the container.
func named(t *testing.T, dir, name, id string) string {
	t.Helper()
	write(t, dir, name, id)
	return dir + "/" + name
}

func TestWatch_StopsTheContainersNamedSinceItBegan(t *testing.T) {
	dir := t.TempDir()
	d := &daemon{live: map[string]container{}}
	d.live[idA] = container{"running", named(t, dir, "sqi-service.cid", idA)}
	stop := newTestClient(t, d).Watch(dir)

	d.live[idB] = container{"running", named(t, dir, "sqi-render.cid", idB)}
	stop()

	if got, want := d.stops(), []string{"kill " + idB}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q: a container named before is left alone", got, want)
	}
}

func TestWatch_ActsOnTheContainersState(t *testing.T) {
	for _, tt := range []struct {
		status string
		want   []string
	}{
		{"running", []string{"kill " + idA}},
		{"paused", []string{"kill " + idA}},
		{"restarting", []string{"kill " + idA}},
		// Never started: removed, so a start still on its way fails.
		{"created", []string{"remove " + idA}},
		{"exited", nil},
	} {
		t.Run(tt.status, func(t *testing.T) {
			dir := t.TempDir()
			d := &daemon{live: map[string]container{}}
			stop := newTestClient(t, d).Watch(dir)
			d.live[idA] = container{tt.status, named(t, dir, "sqi-container.cid", idA)}
			stop()
			if got := d.stops(); !slices.Equal(got, tt.want) {
				t.Errorf("stopped %q, want %q", got, tt.want)
			}
		})
	}
}

// A task can write any container's ID into its file, so only a container the
// daemon records as started with an ID file in the session's directory is
// stopped.
func TestWatch_LeavesAContainerStartedElsewhere(t *testing.T) {
	dir := t.TempDir()
	d := &daemon{live: map[string]container{
		idA: {"running", ""},
		idB: {"running", filepath.Join(t.TempDir(), "sqi-container.cid")},
		idC: {"running", "sqi-relative.cid"},
	}}
	stop := newTestClient(t, d).Watch(dir)
	for i, id := range []string{idA, idB, idC} {
		write(t, dir, fmt.Sprintf("sqi-%d.cid", i), id)
	}
	stop()
	if got := d.stops(); len(got) != 0 {
		t.Errorf("stopped %q, want nothing", got)
	}
}

func TestWatch_AcceptsTheDirectoryThroughALink(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	fsutiltest.SymlinkOrSkip(t, link, target)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{live: map[string]container{}}
	stop := newTestClient(t, d).Watch(link)
	write(t, link, "sqi-container.cid", idA)
	d.live[idA] = container{"running", filepath.Join(resolved, "sqi-container.cid")}
	stop()
	if got, want := d.stops(), []string{"kill " + idA}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q", got, want)
	}
}

func TestWatch_NoContainerNeedsNoDaemon(t *testing.T) {
	c := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		t.Error("the daemon was looked for")
		return nil, os.ErrNotExist
	})
	c.Watch(t.TempDir())()
}

func TestMeasure_AGoneContainerIsNotAskedAboutAgain(t *testing.T) {
	d := &daemon{}
	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	measure := newTestClient(t, d).Measure(dir)
	for range 3 {
		measure(context.Background())
	}
	if n := d.calls.Load(); n != 1 {
		t.Errorf("daemon calls = %d, want 1", n)
	}
}

func TestMeasure_ScansTheDirectoryOnlyWhenItChanges(t *testing.T) {
	d := &daemon{stats: map[string]string{idA: `{"stats":{"anon":1}}`, idB: `{"stats":{"anon":2}}`}}
	dir := t.TempDir()
	// An old change, so that a scan of it is trusted.
	old := time.Now().Add(-time.Hour)
	touch := func(at time.Time) {
		t.Helper()
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(t, dir, "sqi-a.cid", "") // the docker CLI creates the file, then fills it
	touch(old)
	measure := newTestClient(t, d).Measure(dir)
	measure(context.Background())

	write(t, dir, "sqi-a.cid", idA) // filled: the directory's time is unmoved
	write(t, dir, "sqi-b.cid", idB)
	touch(old)
	if got := measure(context.Background()); got != 1 {
		t.Errorf("unchanged directory: Memory = %d, want the known file's 1 and no rescan", got)
	}
	touch(old.Add(time.Minute))
	if got := measure(context.Background()); got != 3 {
		t.Errorf("changed directory: Memory = %d, want 3", got)
	}
}

// A file added in the same clock tick as a scan leaves the directory's time as
// it was, so a scan of a directory just changed is not trusted.
func TestMeasure_RescansARecentlyChangedDirectory(t *testing.T) {
	d := &daemon{stats: map[string]string{idA: `{"stats":{"anon":1}}`}}
	dir := t.TempDir()
	at := time.Now()
	measure := newTestClient(t, d).Measure(dir)
	measure(context.Background())
	write(t, dir, "sqi-a.cid", idA)
	if err := os.Chtimes(dir, at, at); err != nil {
		t.Fatal(err)
	}
	if got := measure(context.Background()); got != 1 {
		t.Errorf("Memory = %d, want 1", got)
	}
}

// A script running a container per frame leaves an ID file for each, so the one
// running when the task is stopped is among the newest of many.
func TestManyIDFiles_TheNewestContainerIsMeasuredAndStopped(t *testing.T) {
	dir := t.TempDir()
	d := &daemon{live: map[string]container{}, stats: map[string]string{}}
	c := newTestClient(t, d)
	stop := c.Watch(dir)
	old := time.Now().Add(-time.Hour)
	var newest string
	for i := range 3 * maxMeasured {
		newest = fmt.Sprintf("%064x", i+1)
		name := fmt.Sprintf("sqi-%03d.cid", i)
		d.live[newest] = container{"exited", named(t, dir, name, newest)}
		d.stats[newest] = `{}`
		if err := os.Chtimes(filepath.Join(dir, name), old, old.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	d.live[newest] = container{"running", d.live[newest].cidFile}
	d.stats[newest] = `{"stats":{"anon":7}}`

	if got := c.Measure(dir)(context.Background()); got != 7 {
		t.Errorf("Memory = %d, want the newest container's 7", got)
	}
	if n := d.calls.Load(); n != maxMeasured {
		t.Errorf("daemon calls = %d, want %d", n, maxMeasured)
	}
	stop()
	if got, want := d.stops(), []string{"kill " + newest}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q", got, want)
	}
}

// The sampler's failure to find the daemon is not held against stopping.
func TestWatch_LooksForTheDaemonAgainAfterAFailure(t *testing.T) {
	dir := t.TempDir()
	d := &daemon{live: map[string]container{}}
	c := newTestClient(t, d)
	found, failed := c.resolve, false
	c.resolve = func(ctx context.Context) (dialFunc, error) {
		if !failed {
			failed = true
			return nil, os.ErrDeadlineExceeded
		}
		return found(ctx)
	}
	stop := c.Watch(dir)
	d.live[idA] = container{"running", named(t, dir, "sqi-container.cid", idA)}
	c.Measure(dir)(context.Background())
	stop()
	if got, want := d.stops(), []string{"kill " + idA}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q", got, want)
	}
}

// `docker run` creates the ID file before the container, so a service an
// earlier action started in the background may not have filled its file yet.
func TestWatch_LeavesAContainerWhoseFileWasStillEmpty(t *testing.T) {
	dir := t.TempDir()
	d := &daemon{live: map[string]container{}}
	write(t, dir, "sqi-service.cid", "")
	stop := newTestClient(t, d).Watch(dir)
	d.live[idA] = container{"running", named(t, dir, "sqi-service.cid", idA)}
	d.live[idB] = container{"running", named(t, dir, "sqi-render.cid", idB)}
	stop()
	if got, want := d.stops(), []string{"kill " + idB}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q", got, want)
	}
}

// A `docker` that is a script can leave a child holding its output open.
func TestWorkerHost_ACLIHoldingItsOutputOpenIsBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	t.Setenv("DOCKER_HOST", "")
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n/bin/sleep 30 &\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if got, err := workerHost(context.Background()); err == nil {
		t.Errorf("workerHost = %q, want an error", got)
	}
	if took := time.Since(start); took > contextTimeout+5*time.Second {
		t.Errorf("workerHost took %v", took)
	}
}

// Stops that wait for a lookup share its failure, so a daemon slow to fail does
// not hold a worker's shutdown once for every task.
func TestDaemon_WaitingCallersShareOneFailedLookup(t *testing.T) {
	var resolves atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	c := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		if resolves.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil, os.ErrDeadlineExceeded
	})
	// Each reading of the clock is later than the one before.
	var ticks atomic.Int64
	asked := make(chan struct{}, 8)
	c.now = func() time.Time {
		at := time.Unix(ticks.Add(1), 0)
		asked <- struct{}{}
		return at
	}
	var wg sync.WaitGroup
	retry := func() {
		wg.Go(func() {
			if _, err := c.daemon(context.Background(), true); err == nil {
				t.Error("daemon succeeded")
			}
		})
	}
	retry()
	<-entered
	<-asked
	retry()
	<-asked // the second has noted when it asked, and now waits for the first
	close(release)
	wg.Wait()
	if n := resolves.Load(); n != 1 {
		t.Errorf("resolves = %d, want 1", n)
	}
}

// The daemon records a relative --cidfile as it was given, which does not say
// whose it is. The warning names the cause.
func TestWatch_ExplainsARelativeIDFile(t *testing.T) {
	d := &daemon{live: map[string]container{idA: {"running", "sqi-relative.cid"}}}
	c := newTestClient(t, d)
	var logged bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&logged, nil))
	dir := t.TempDir()
	stop := c.Watch(dir)
	write(t, dir, "sqi-relative.cid", idA)
	stop()
	if got := d.stops(); len(got) != 0 {
		t.Errorf("stopped %q, want nothing", got)
	}
	if out := logged.String(); !strings.Contains(out, "relative path") {
		t.Errorf("log = %q, want it to name the relative path", out)
	}
}

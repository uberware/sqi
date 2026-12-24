// SPDX-License-Identifier: AGPL-3.0-or-later

package dockermem

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var (
	idA = strings.Repeat("a", 64)
	idB = strings.Repeat("b", 64)
	idC = strings.Repeat("c", 64)
)

// daemon is a fake Docker daemon answering stats for the containers in stats,
// by ID, with that memory_stats object.
type daemon struct {
	stats map[string]string
	calls atomic.Int32
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.calls.Add(1)
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/stats")
	body, ok := d.stats[id]
	if !ok || r.URL.Query().Get("one-shot") != "true" || r.URL.Query().Get("stream") != "false" {
		http.NotFound(w, r)
		return
	}
	fmt.Fprintf(w, `{"memory_stats":%s}`, body)
}

func newTestReader(t *testing.T, d *daemon) *Reader {
	t.Helper()
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	return newReader(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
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

	if got := newTestReader(t, d).Memory(context.Background(), dir); got != 123 {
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

	if got := newTestReader(t, d).Memory(context.Background(), dir); got != 0 {
		t.Errorf("Memory = %d, want nothing", got)
	}
	if n := d.calls.Load(); n != 0 {
		t.Errorf("daemon calls = %d, want none", n)
	}
}

func TestMemory_GoneContainerAndUnreachableDaemonCountNothing(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	if got := newTestReader(t, &daemon{}).Memory(context.Background(), dir); got != 0 {
		t.Errorf("gone container: Memory = %d", got)
	}
	r := newReader(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		return func(context.Context) (net.Conn, error) { return nil, os.ErrNotExist }, nil
	})
	if got := r.Memory(context.Background(), dir); got != 0 {
		t.Errorf("no daemon: Memory = %d", got)
	}
	if got := r.Memory(context.Background(), filepath.Join(dir, "removed")); got != 0 {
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
	r := newReader(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		resolves++
		return dialerFor("tcp://10.0.0.1:2375")
	})
	now := time.Unix(1000, 0)
	r.now = func() time.Time { return now }
	for range 3 {
		r.Memory(context.Background(), dir)
	}
	if resolves != 1 {
		t.Errorf("resolves = %d within the retry interval, want 1", resolves)
	}
	now = now.Add(resolveRetry)
	r.Memory(context.Background(), dir)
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
	if err := os.Symlink(filepath.Join(dir, "id"), link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if got := readID(link); got != "" {
		t.Errorf("readID(link) = %q, want nothing", got)
	}
}

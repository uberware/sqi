// SPDX-License-Identifier: AGPL-3.0-or-later

package containers

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func openLedger(t *testing.T, dir string) *Ledger {
	t.Helper()
	l, err := OpenLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func record(t *testing.T, l *Ledger, workDir string) (forget func()) {
	t.Helper()
	return l.Recorder(slog.New(slog.DiscardHandler))(workDir)
}

func records(t *testing.T, l *Ledger) int {
	t.Helper()
	ents, err := os.ReadDir(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

func TestSweep_StopsTheContainersOfSessionsLeftOpen(t *testing.T) {
	d := &daemon{live: map[string]container{}}
	dir := t.TempDir()
	killed, ended, other := t.TempDir(), t.TempDir(), t.TempDir()
	l := openLedger(t, dir)
	record(t, l, killed)
	record(t, l, ended)()
	// Another worker on this host, with its own data directory.
	record(t, openLedger(t, t.TempDir()), other)
	d.live[idA] = container{"running", named(t, killed, "sqi-render.cid", idA)}
	d.live[idB] = container{"running", named(t, ended, "sqi-render.cid", idB)}
	d.live[idC] = container{"running", named(t, other, "sqi-render.cid", idC)}

	next := openLedger(t, dir)
	newTestClient(t, d).Sweep(t.Context(), next)

	if got, want := d.stops(), []string{"kill " + idA}; !slices.Equal(got, want) {
		t.Errorf("stopped %q, want %q", got, want)
	}
	if n := records(t, next); n != 0 {
		t.Errorf("records left = %d, want 0", n)
	}
}

// A file in a dead session's directory can hold any container's ID.
func TestSweep_LeavesAContainerStartedElsewhere(t *testing.T) {
	session := t.TempDir()
	d := &daemon{live: map[string]container{
		idA: {"running", ""},
		idB: {"running", filepath.Join(t.TempDir(), "sqi-render.cid")},
		idC: {"running", "sqi-relative.cid"},
	}}
	write(t, session, "sqi-1.cid", idA)
	write(t, session, "sqi-2.cid", idB)
	write(t, session, "sqi-3.cid", idC)
	l := openLedger(t, t.TempDir())
	record(t, l, session)
	newTestClient(t, d).Sweep(t.Context(), l)
	if got := d.stops(); len(got) != 0 {
		t.Errorf("stopped %q, want nothing", got)
	}
	if n := records(t, l); n != 0 {
		t.Errorf("records left = %d, want 0", n)
	}
}

func TestSweep_KeepsTheRecordWhenTheDaemonCannotBeAsked(t *testing.T) {
	session := t.TempDir()
	write(t, session, "sqi-render.cid", idA)
	for name, resolve := range map[string]func(context.Context) (dialFunc, error){
		"not found": func(context.Context) (dialFunc, error) { return nil, os.ErrNotExist },
		"refuses": func(context.Context) (dialFunc, error) {
			return func(context.Context) (net.Conn, error) { return nil, os.ErrPermission }, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := openLedger(t, t.TempDir())
			record(t, l, session)
			var logged bytes.Buffer
			newClient(slog.New(slog.NewTextHandler(&logged, nil)), resolve).Sweep(t.Context(), l)
			if n := records(t, l); n != 1 {
				t.Errorf("records left = %d, want 1", n)
			}
			if !strings.Contains(logged.String(), idA) {
				t.Errorf("log = %q, want it to name the container", logged.String())
			}

			d := &daemon{live: map[string]container{idA: {"running", filepath.Join(session, "sqi-render.cid")}}}
			newTestClient(t, d).Sweep(t.Context(), l)
			if got, want := d.stops(), []string{"kill " + idA}; !slices.Equal(got, want) {
				t.Errorf("the next sweep stopped %q, want %q", got, want)
			}
			if n := records(t, l); n != 0 {
				t.Errorf("records left = %d, want 0", n)
			}
		})
	}
}

func TestSweep_KeepsTheRecordOfADirectoryItCannotRead(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory mode that stops this user")
	}
	session := t.TempDir()
	d := &daemon{live: map[string]container{idA: {"running", named(t, session, "sqi-render.cid", idA)}}}
	l := openLedger(t, t.TempDir())
	record(t, l, session)
	if err := os.Chmod(session, 0); err != nil {
		t.Fatal(err)
	}
	c := newTestClient(t, d)
	var logged bytes.Buffer
	c.logger = slog.New(slog.NewTextHandler(&logged, nil))
	c.Sweep(t.Context(), l)
	if err := os.Chmod(session, 0o700); err != nil {
		t.Fatal(err)
	}
	if n := records(t, l); n != 1 || !strings.Contains(logged.String(), "may still be running") {
		t.Errorf("records left = %d, log = %q; want 1 and a warning", n, logged.String())
	}
	c.Sweep(t.Context(), l)
	if got, want := d.stops(), []string{"kill " + idA}; !slices.Equal(got, want) {
		t.Errorf("the next sweep stopped %q, want %q", got, want)
	}
}

func TestSweep_AnUnresponsiveDaemonIsBounded(t *testing.T) {
	l := openLedger(t, t.TempDir())
	for i := range 2 * maxStopping {
		session := t.TempDir()
		write(t, session, "sqi-render.cid", strings.Repeat(string("0123456789abcdef"[i%16]), 63)+string("0123456789abcdef"[i/16]))
		record(t, l, session)
	}
	c := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		return func(ctx context.Context) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, nil
	})
	start := time.Now()
	c.Sweep(t.Context(), l)
	if took := time.Since(start); took > StopTimeout+2*time.Second {
		t.Errorf("Sweep took %v, want at most about %v", took, StopTimeout)
	}
}

func TestSweep_NoContainerNeedsNoDaemon(t *testing.T) {
	l := openLedger(t, t.TempDir())
	record(t, l, t.TempDir())
	record(t, l, filepath.Join(t.TempDir(), "removed"))
	write(t, l.dir, "cut-short", "")
	write(t, l.dir, "relative", "sessions/x")
	c := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		t.Error("the daemon was looked for")
		return nil, os.ErrNotExist
	})
	c.Sweep(t.Context(), l)
	if n := records(t, l); n != 0 {
		t.Errorf("records left = %d, want 0", n)
	}
}

func TestLedger_ANilOneRecordsNothing(t *testing.T) {
	var l *Ledger
	record(t, l, t.TempDir())()
}

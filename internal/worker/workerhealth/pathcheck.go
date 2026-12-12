// SPDX-License-Identifier: AGPL-3.0-or-later

package workerhealth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"time"
)

// StatFunc checks one required path, returning nil when it is usable. Its
// error should not repeat the path: the monitor's reason already names it.
type StatFunc func(path string) error

// DefaultStat is the production [StatFunc]: an [os.Stat], then opening the
// directory and reading one name from it. Reading an empty directory (io.EOF)
// passes. A stale network mount can hang in any of the three, which is why the
// monitor runs each check on its own goroutine with a timeout.
func DefaultStat(path string) error {
	if _, err := os.Stat(path); err != nil {
		return withoutPath(err)
	}
	f, err := os.Open(path)
	if err != nil {
		return withoutPath(err)
	}
	defer f.Close()
	if _, err := f.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return withoutPath(err)
	}
	return nil
}

// withoutPath turns a *fs.PathError into "<op>: <cause>", dropping the path
// the reason names already.
func withoutPath(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}

// pathState is one required path's latest verdict. Its fields are protected
// by Monitor.mu.
type pathState struct {
	path string
	// checked is false until the first check returns or times out.
	checked bool
	// inFlight is true while a check goroutine has not returned, including
	// one abandoned after its timeout.
	inFlight bool
	// overran is true when the in-flight check was marked timed out. Its late
	// return can record a failure but never a pass: only a check that
	// finishes within CheckTimeout clears the path.
	overran bool
	// failure is the path's reason, "" while it passes.
	failure string
}

// checkOnce checks every path that has no check in flight, concurrently, and
// waits up to CheckTimeout for them. A check still running then is marked
// failed with the timeout and left behind; its path is not checked again
// until it returns. A late error replaces the timeout, but a late pass does
// not: the path stays failed until a later check finishes in time, so a mount
// that is slow rather than hung never reads healthy.
func (m *Monitor) checkOnce(ctx context.Context) {
	type started struct {
		p    *pathState
		done <-chan struct{}
	}
	var pending []started
	for _, p := range m.paths {
		if done := m.startCheck(p); done != nil {
			pending = append(pending, started{p, done})
		}
	}
	if len(pending) == 0 {
		return
	}
	timer := time.NewTimer(m.cfg.CheckTimeout)
	defer timer.Stop()
	expired := false
	for _, s := range pending {
		if !expired {
			select {
			case <-s.done:
				continue
			case <-ctx.Done():
				return
			case <-timer.C:
				expired = true
			}
		}
		m.markTimedOut(s.p)
	}
}

// startCheck starts a check of p on its own goroutine and returns a channel
// closed when it returns, or nil when an earlier check of p is still running.
func (m *Monitor) startCheck(p *pathState) <-chan struct{} {
	m.mu.Lock()
	if p.inFlight {
		m.mu.Unlock()
		return nil
	}
	p.inFlight = true
	m.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		err := m.stat(p.path)
		failure := ""
		if err != nil {
			failure = fmt.Sprintf("%s: %v", p.path, err)
		}
		m.mu.Lock()
		p.inFlight = false
		overran := p.overran
		p.overran = false
		change := pathUnchanged
		if !overran || failure != "" {
			change = m.setFailureLocked(p, failure)
		}
		m.mu.Unlock()
		m.logChange(p.path, failure, change)
	}()
	return done
}

// markTimedOut fails p with the timeout if its check is still running.
func (m *Monitor) markTimedOut(p *pathState) {
	failure := fmt.Sprintf("%s: stat timed out after %s", p.path, m.cfg.CheckTimeout)
	m.mu.Lock()
	change := pathUnchanged
	if p.inFlight {
		p.overran = true
		change = m.setFailureLocked(p, failure)
	}
	m.mu.Unlock()
	m.logChange(p.path, failure, change)
}

// pathChange is what a new verdict changed about a path, for logging.
type pathChange int

const (
	pathUnchanged pathChange = iota
	pathFailed               // failing, or failing for a different reason
	pathRecovered            // passing after a failure
)

// setFailureLocked records p's verdict, signals [Monitor.Changed] when it
// differs from the last, and reports what changed. Monitor.mu must be held.
func (m *Monitor) setFailureLocked(p *pathState, failure string) pathChange {
	wasChecked, was := p.checked, p.failure
	p.checked, p.failure = true, failure
	if !wasChecked || failure != was {
		m.signalLocked()
	}
	switch {
	case failure != "" && failure != was:
		return pathFailed
	case failure == "" && wasChecked && was != "":
		return pathRecovered
	}
	return pathUnchanged
}

// logChange logs a change setFailureLocked reported. It is called after
// Monitor.mu is released, so a slow log sink never holds up Reason.
func (m *Monitor) logChange(path, failure string, change pathChange) {
	switch change {
	case pathFailed:
		m.logger.WarnContext(context.Background(), "workerhealth: required path failed",
			slog.String("path", path), slog.String("reason", failure))
	case pathRecovered:
		m.logger.InfoContext(context.Background(), "workerhealth: required path passes again", slog.String("path", path))
	case pathUnchanged:
	}
}

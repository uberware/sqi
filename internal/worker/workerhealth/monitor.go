// SPDX-License-Identifier: AGPL-3.0-or-later

// Package workerhealth decides whether this worker is fit to take work. A
// [Monitor] checks the configured required paths (health.required_paths)
// every check interval, and counts failures in a row that are the worker's
// own (health.fault_limit). Its verdict, [Monitor.Reason], stops the lease
// loop requesting work and makes the executor hand back an assignment that
// arrives anyway; [Monitor.ReportedReason], the same verdict without a path
// still waiting for its first check, is reported on the heartbeat.
//
// The worker recovers by itself: a path passes again when a later check
// returns cleanly, and the fault verdict ends after health.fault_cooldown. A
// failing path outranks the fault verdict.
package workerhealth

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
)

// Monitor holds the worker's health verdict. It is safe for concurrent use.
type Monitor struct {
	cfg    workerconfig.HealthConfig
	stat   StatFunc
	now    func() time.Time
	logger *slog.Logger

	// afterFunc arms the timer that ends a fault verdict's cooldown; tests
	// replace it.
	afterFunc func(d time.Duration, f func()) *time.Timer

	// onRound, when set (by tests), is called after each check round in Run.
	onRound func()

	mu    sync.Mutex
	paths []*pathState
	// faults counts worker faults in a row.
	faults int
	// faultUntil is when the fault verdict ends; zero while it is not in
	// force.
	faultUntil time.Time
	// changed is closed, and replaced, at each change of verdict.
	changed chan struct{}
}

// New builds a Monitor for cfg. A nil stat is [DefaultStat], a nil now is
// [time.Now], and a nil logger discards. Paths are reported in cfg's order,
// and none counts as healthy until its first check returns, so the worker
// takes no work before [Monitor.Run] has looked.
func New(cfg workerconfig.HealthConfig, stat StatFunc, now func() time.Time, logger *slog.Logger) *Monitor {
	if stat == nil {
		stat = DefaultStat
	}
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = workerconfig.DefaultHealthCheckInterval
	}
	if cfg.CheckTimeout <= 0 {
		cfg.CheckTimeout = workerconfig.DefaultHealthCheckTimeout
	}
	m := &Monitor{cfg: cfg, stat: stat, now: now, logger: logger, afterFunc: time.AfterFunc, changed: make(chan struct{})}
	for _, p := range cfg.RequiredPaths {
		m.paths = append(m.paths, &pathState{path: p})
	}
	return m
}

// Run checks every required path at once and then every CheckInterval,
// returning when ctx is done. With no required paths it returns at once: the
// fault verdict needs no goroutine.
func (m *Monitor) Run(ctx context.Context) {
	if len(m.paths) == 0 {
		return
	}
	ticker := time.NewTicker(m.cfg.CheckInterval)
	defer ticker.Stop()
	for {
		m.checkOnce(ctx)
		if m.onRound != nil {
			m.onRound()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Changed returns a channel closed at the monitor's next change of verdict: a
// path's verdict flips, the fault verdict trips, or its cooldown ends. Take it
// before reading [Monitor.Reason] and a change in between is not missed.
func (m *Monitor) Changed() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changed
}

// signalLocked wakes everyone holding the channel [Monitor.Changed] returned.
// m.mu must be held, so a reader that took the channel before the change is
// always woken.
func (m *Monitor) signalLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// endCooldown is the cooldown timer's callback: it ends the fault verdict if
// its time has passed.
func (m *Monitor) endCooldown() {
	m.mu.Lock()
	ended := false
	if !m.faultUntil.IsZero() && !m.now().Before(m.faultUntil) {
		m.faultUntil = time.Time{}
		m.faults = 0
		m.signalLocked()
		ended = true
	}
	m.mu.Unlock()
	if ended {
		m.logCooldownOver()
	}
}

// Reason returns why this worker should take no work, or "" when it is
// healthy: the first required path not yet checked or failing, in configured
// order, or else the fault verdict while it is in force. The fault verdict
// names only the count: every caller who may read workers sees the reported
// reason, and a fault's message can name another owner's files, so the last
// fault's message is in the worker's log line instead.
func (m *Monitor) Reason() string {
	reason, ended := m.reason(false)
	if ended {
		m.logCooldownOver()
	}
	return reason
}

// ReportedReason is [Monitor.Reason] as the worker reports it on its
// heartbeat: a required path not yet checked is passed over, since it is no
// fault of the worker's and reporting it would mark the worker unhealthy for a
// moment at every start. The worker still takes no work until it is checked.
func (m *Monitor) ReportedReason() string {
	reason, ended := m.reason(true)
	if ended {
		m.logCooldownOver()
	}
	return reason
}

// reason is Reason's read under m.mu, passing over unchecked paths when
// skipUnchecked; ended reports that the fault verdict's cooldown has just
// passed.
func (m *Monitor) reason(skipUnchecked bool) (reason string, ended bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.paths {
		switch {
		case !p.checked && skipUnchecked:
		case !p.checked:
			return p.path + ": not checked yet", false
		case p.failure != "":
			return p.failure, false
		}
	}
	inForce, ended := m.faultVerdictLocked()
	if !inForce {
		return "", ended
	}
	return fmt.Sprintf("%d worker faults in a row", m.cfg.FaultLimit), false
}

// faultVerdictLocked reports whether the fault verdict is in force, ending it
// (with the count back at 0) once its cooldown has passed, which it reports as
// ended. m.mu must be held.
func (m *Monitor) faultVerdictLocked() (inForce, ended bool) {
	if m.faultUntil.IsZero() {
		return false, false
	}
	if m.now().Before(m.faultUntil) {
		return true, false
	}
	m.faultUntil = time.Time{}
	m.faults = 0
	m.signalLocked()
	return false, true
}

// logCooldownOver logs the end of a fault verdict, outside m.mu.
func (m *Monitor) logCooldownOver() {
	m.logger.InfoContext(context.Background(), "workerhealth: worker-fault cooldown over; taking work again")
}

// ObserveOutcome counts a finished attempt (it satisfies
// executor.FaultObserver). A worker fault adds to the run of faults, any other
// outcome ends it, and the run reaching FaultLimit makes the worker unhealthy
// for FaultCooldown. While that verdict is in force, outcomes of the attempts
// still finishing are not counted. A FaultLimit of 0 counts nothing.
func (m *Monitor) ObserveOutcome(workerFault bool, reason string) {
	if m.cfg.FaultLimit <= 0 {
		return
	}
	ended, tripped := m.countOutcome(workerFault)
	if ended {
		m.logCooldownOver()
	}
	if tripped {
		m.afterFunc(m.cfg.FaultCooldown, m.endCooldown)
		m.logger.WarnContext(context.Background(), "workerhealth: worker faults in a row reached the limit; taking no work until the cooldown ends",
			slog.Int("fault_limit", m.cfg.FaultLimit),
			slog.Duration("fault_cooldown", m.cfg.FaultCooldown),
			slog.String("last_fault", reason))
	}
}

// countOutcome is ObserveOutcome's update under m.mu. An outcome while the
// verdict is in force is ignored. ended reports that the verdict's cooldown
// had just passed, and tripped that this outcome started a new verdict.
func (m *Monitor) countOutcome(workerFault bool) (ended, tripped bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inForce, ended := m.faultVerdictLocked()
	switch {
	case inForce:
		return false, false
	case !workerFault:
		m.faults = 0
		return ended, false
	}
	m.faults++
	if m.faults < m.cfg.FaultLimit {
		return ended, false
	}
	m.faultUntil = m.now().Add(m.cfg.FaultCooldown)
	m.signalLocked()
	return ended, true
}

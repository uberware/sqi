// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"testing"
	"time"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/heartbeat"
	"github.com/uberware/sqi/internal/worker/lease"
	"github.com/uberware/sqi/internal/worker/workerhealth"
)

// The monitor is what start.go hands to the executor and the lease loop.
var (
	_ executor.FaultObserver = (*workerhealth.Monitor)(nil)
	_ executor.HealthGate    = (*workerhealth.Monitor)(nil)
	_ lease.Gate             = (*workerhealth.Monitor)(nil)
)

// TestHeartbeatState_ReportsAttemptsAndHealth pins that the heartbeat's state
// source still reports held attempts (the executor's AttemptSource, which an
// embedding wrapper could hide) and adds the monitor's verdict.
func TestHeartbeatState_ReportsAttemptsAndHealth(t *testing.T) {
	mon := workerhealth.New(workerconfig.HealthConfig{RequiredPaths: []string{"/mnt/projects"}}, nil, nil, nil)
	var state heartbeat.StateSource = heartbeatState{health: mon}
	if _, ok := state.(heartbeat.AttemptSource); !ok {
		t.Error("the heartbeat state source does not report attempts")
	}
	hs, ok := state.(heartbeat.HealthSource)
	if !ok {
		t.Fatal("the heartbeat state source does not report health")
	}
	// Before its first check the path closes the lease gate but is not
	// reported to the server.
	if mon.Reason() == "" {
		t.Fatal("the monitor's Reason() is healthy before its first check")
	}
	if got := hs.HealthReason(); got != "" {
		t.Errorf("HealthReason() = %q before the first check, want none reported", got)
	}
	faulty := workerhealth.New(workerconfig.HealthConfig{FaultLimit: 1, FaultCooldown: time.Hour}, nil, nil, nil)
	faulty.ObserveOutcome(true, "boom")
	if got, want := (heartbeatState{health: faulty}).HealthReason(), faulty.Reason(); got == "" || got != want {
		t.Errorf("HealthReason() = %q, want the monitor's %q", got, want)
	}
}

// TestLeaseConfig_CarriesTheGate pins that the lease loop is given the gate.
func TestLeaseConfig_CarriesTheGate(t *testing.T) {
	mon := workerhealth.New(workerconfig.HealthConfig{}, nil, nil, nil)
	if got := leaseConfig(nil, "w-1", "inst-1", mon, nil); got.Gate != lease.Gate(mon) {
		t.Fatalf("leaseConfig(...).Gate = %v, want the monitor", got.Gate)
	}
}

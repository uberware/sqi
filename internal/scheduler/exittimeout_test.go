// SPDX-License-Identifier: AGPL-3.0-or-later

package scheduler

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
)

func TestConvertEnvironment_ExitTimeout(t *testing.T) {
	cases := []struct {
		name    string
		timeout int
		want    int
	}{
		{"no timeout", 0, 300},
		{"own timeout", 900, 900},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			onExit := &openjd.Action{Command: "exit", TimeoutSeconds: tc.timeout}
			env := openjd.Environment{
				Name: "Env",
				Script: &openjd.EnvironmentScript{Actions: openjd.EnvironmentActions{
					OnEnter: &openjd.Action{Command: "enter"},
					OnExit:  onExit,
				}},
			}

			got := convertEnvironment(env, false, false, 0)

			if got.OnExit == nil || got.OnExit.TimeoutSeconds != tc.want {
				t.Errorf("OnExit = %+v, want TimeoutSeconds %d", got.OnExit, tc.want)
			}
			if got.OnEnter == nil || got.OnEnter.TimeoutSeconds != 0 {
				t.Errorf("OnEnter = %+v, want TimeoutSeconds 0", got.OnEnter)
			}
			if onExit.TimeoutSeconds != tc.timeout {
				t.Errorf("template OnExit TimeoutSeconds = %d, want %d", onExit.TimeoutSeconds, tc.timeout)
			}
		})
	}

	t.Run("no onExit", func(t *testing.T) {
		env := openjd.Environment{
			Name: "Env",
			Script: &openjd.EnvironmentScript{Actions: openjd.EnvironmentActions{
				OnEnter: &openjd.Action{Command: "enter"},
			}},
		}
		if got := convertEnvironment(env, false, false, 0); got.OnExit != nil {
			t.Errorf("OnExit = %+v, want nil", got.OnExit)
		}
	})
}

func TestBuildAssignMsg_ExitTimeoutDefault(t *testing.T) {
	st := newCheckedFake(t)
	task, worker, job, step, queue := buildFixture(t, stallEnvTemplate, store.TemplateFormatJSON, "Render")

	msg, err := buildAssignMsg(t.Context(), task, worker, job, step, queue, 0, newStorageLocations(st), openjd.ExprLimits{})
	if err != nil {
		t.Fatalf("buildAssignMsg: %v", err)
	}

	if msg.OnRun == nil || msg.OnRun.TimeoutSeconds != 0 {
		t.Errorf("OnRun = %+v, want TimeoutSeconds 0", msg.OnRun)
	}
	if len(msg.Environments) != 2 {
		t.Fatalf("environments = %d, want 2", len(msg.Environments))
	}
	for _, env := range msg.Environments {
		if env.OnEnter == nil || env.OnEnter.TimeoutSeconds != 0 {
			t.Errorf("%s OnEnter = %+v, want TimeoutSeconds 0", env.Name, env.OnEnter)
		}
		if env.OnExit == nil || env.OnExit.TimeoutSeconds != 300 {
			t.Errorf("%s OnExit = %+v, want TimeoutSeconds 300", env.Name, env.OnExit)
		}
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/worker/openjd"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestOverlayEnv(t *testing.T) {
	over := map[string]string{"CUDA_VISIBLE_DEVICES": "1"}
	for name, tt := range map[string]struct {
		fold bool
		want map[string]string
	}{
		"names are case sensitive": {false, map[string]string{"Cuda_Visible_Devices": "0", "CUDA_VISIBLE_DEVICES": "1"}},
		"names fold case":          {true, map[string]string{"CUDA_VISIBLE_DEVICES": "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{"Cuda_Visible_Devices": "0"}
			overlayEnv(env, over, tt.fold)
			if !maps.Equal(env, tt.want) {
				t.Errorf("env = %v, want %v", env, tt.want)
			}
		})
	}
}

func TestEnvLayers_Onto(t *testing.T) {
	set := func(name, value string) openjd.EnvOp {
		return openjd.EnvOp{Kind: openjd.EnvOpSet, Name: name, Value: value}
	}
	unset := func(name string) openjd.EnvOp {
		return openjd.EnvOp{Kind: openjd.EnvOpUnset, Name: name}
	}
	for _, tc := range []struct {
		name     string
		base     map[string]string
		layers   [][]openjd.EnvOp // outer to inner
		foldCase bool
		want     map[string]string
	}{
		{
			name:   "inner unset beats outer set",
			layers: [][]openjd.EnvOp{{set("V", "a")}, {unset("V")}},
			want:   map[string]string{},
		},
		{
			name:   "inner set beats outer unset",
			base:   map[string]string{"V": "base"},
			layers: [][]openjd.EnvOp{{unset("V")}, {set("V", "b")}},
			want:   map[string]string{"V": "b"},
		},
		{
			name:   "unset then set in one layer",
			base:   map[string]string{"V": "base"},
			layers: [][]openjd.EnvOp{{unset("V"), set("V", "c")}},
			want:   map[string]string{"V": "c"},
		},
		{
			name:   "set then unset in one layer",
			base:   map[string]string{"V": "base"},
			layers: [][]openjd.EnvOp{{set("V", "c"), unset("V")}},
			want:   map[string]string{},
		},
		{
			name:     "Windows names fold",
			base:     map[string]string{"Path": `C:\w`},
			layers:   [][]openjd.EnvOp{{set("PATH", `C:\e`)}},
			foldCase: true,
			want:     map[string]string{"PATH": `C:\e`},
		},
		{
			name:     "Windows unset folds",
			base:     map[string]string{"Path": `C:\w`},
			layers:   [][]openjd.EnvOp{{unset("PATH")}},
			foldCase: true,
			want:     map[string]string{},
		},
		{
			name:     "Windows names fold within a layer",
			base:     map[string]string{"Path": `C:\w`},
			layers:   [][]openjd.EnvOp{{unset("PATH"), set("path", `C:\e`), set("Path", `C:\f`)}},
			foldCase: true,
			want:     map[string]string{"Path": `C:\f`},
		},
		{
			name:     "Windows unset folds within a layer",
			layers:   [][]openjd.EnvOp{{set("Path", `C:\e`), unset("PATH")}},
			foldCase: true,
			want:     map[string]string{},
		},
		{
			name:   "POSIX names do not fold",
			base:   map[string]string{"Path": "x"},
			layers: [][]openjd.EnvOp{{set("PATH", "y")}},
			want:   map[string]string{"Path": "x", "PATH": "y"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{}
			maps.Copy(env, tc.base)
			for _, ops := range tc.layers {
				layer := newEnvLayer(nil)
				for _, op := range ops {
					layer.apply(op, tc.foldCase)
				}
				layer.onto(env, tc.foldCase)
			}
			if !maps.Equal(env, tc.want) {
				t.Errorf("env = %v, want %v", env, tc.want)
			}
		})
	}
}

func TestLookupEnv(t *testing.T) {
	env := map[string]string{"Path": "x", "EMPTY": ""}
	for _, tc := range []struct {
		name      string
		foldCase  bool
		wantValue string
		wantOK    bool
	}{
		{"Path", false, "x", true},
		{"PATH", false, "", false},
		{"PATH", true, "x", true},
		{"EMPTY", false, "", true},
		{"MISSING", true, "", false},
	} {
		if value, ok := lookupEnv(env, tc.name, tc.foldCase); value != tc.wantValue || ok != tc.wantOK {
			t.Errorf("lookupEnv(%q, foldCase %t) = %q, %t; want %q, %t",
				tc.name, tc.foldCase, value, ok, tc.wantValue, tc.wantOK)
		}
	}
}

// showV returns a script that runs before, then prints label and what the
// action itself sees as V.
func showV(label, before string) *protocol.Action {
	return shEnvAction(before + "\n" + `echo "` + label + ` [${V-unset}]"`)
}

// shownV returns the lines showV's scripts printed, in order.
func shownV(rec *recordingSink) []string {
	return slices.DeleteFunc(rec.lines("stdout"), func(line string) bool { return !strings.Contains(line, "[") })
}

// TestEnvironmentLayers covers what each action of a session, and its task,
// sees as V when environment a is entered before environment b.
func TestEnvironmentLayers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	const (
		setA   = "echo 'openjd_env: V=a'"
		setX   = "echo 'openjd_env: V=x'"
		unsetV = "echo 'openjd_unset_env: V'"
	)
	varsA, varsB := map[string]string{"V": "a"}, map[string]string{"V": "b"}
	for _, tc := range []struct {
		name                  string
		aVars, bVars          map[string]string
		aEnter, bEnter, bExit string // run before the action prints V
		aIn, bIn, task        string
		bOut, aOut            string
	}{
		{
			name: "inner unset is undone on exit", aEnter: setA, bEnter: unsetV,
			aIn: "base", bIn: "a", task: "unset", bOut: "unset", aOut: "a",
		},
		{
			name: "later variables beat an earlier unset", aEnter: unsetV, bVars: varsB,
			aIn: "base", bIn: "b", task: "b", bOut: "b", aOut: "unset",
		},
		{
			name: "later variables beat an earlier directive", aEnter: setA, bVars: varsB,
			aIn: "base", bIn: "b", task: "b", bOut: "b", aOut: "a",
		},
		{
			name: "outer variables reach inner actions", aVars: varsA,
			aIn: "a", bIn: "a", task: "a", bOut: "a", aOut: "a",
		},
		{
			name: "onExit cannot set", aVars: varsA, bExit: setX,
			aIn: "a", bIn: "a", task: "a", bOut: "a", aOut: "a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("V", "base")
			rec := &recordingSink{}
			s, err := newOutputTestManager(t).Create(context.Background(), &protocol.AssignMsg{
				JobID: "j",
				Environments: []protocol.AssignEnvironment{
					{Name: "a", Variables: tc.aVars, OnEnter: showV("a-in", tc.aEnter), OnExit: showV("a-out", "")},
					{Name: "b", Variables: tc.bVars, OnEnter: showV("b-in", tc.bEnter), OnExit: showV("b-out", tc.bExit)},
				},
			}, WithOutput(rec.sink))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			task, ok := s.ActionEnv(nil)["V"]
			if !ok {
				task = "unset"
			}
			if task != tc.task {
				t.Errorf("task sees V as %q; want %q", task, tc.task)
			}
			if err := s.ExitEnvironments(context.Background(), nopLogger()); err != nil {
				t.Fatalf("ExitEnvironments: %v", err)
			}
			want := []string{
				"a-in [" + tc.aIn + "]", "b-in [" + tc.bIn + "]",
				"b-out [" + tc.bOut + "]", "a-out [" + tc.aOut + "]",
			}
			if got := shownV(rec); !slices.Equal(got, want) {
				t.Errorf("actions printed %q; want %q", got, want)
			}
		})
	}
}

// An environment's variables are undone even when it has no onExit to run.
func TestEnvironmentLayers_UndoneWithoutOnExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	s, err := newOutputTestManager(t).Create(context.Background(), &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "a", Variables: map[string]string{"V": "a"}, OnExit: showV("a-out", "")},
			{Name: "b", Variables: map[string]string{"V": "b"}},
		},
	}, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.ExitEnvironments(context.Background(), nopLogger()); err != nil {
		t.Fatalf("ExitEnvironments: %v", err)
	}
	if got, want := shownV(rec), []string{"a-out [a]"}; !slices.Equal(got, want) {
		t.Errorf("actions printed %q; want %q", got, want)
	}
}

// An environment whose onEnter fails is exited with its variables, and the ones
// around it are then exited without them.
func TestEnvironmentLayers_FailedEnterIsExited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	_, err := newOutputTestManager(t).Create(context.Background(), &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "a", Variables: map[string]string{"V": "a"}, OnExit: showV("a-out", "")},
			{Name: "b", Variables: map[string]string{"V": "b"}, OnEnter: shEnvAction("exit 1"), OnExit: showV("b-out", "")},
		},
	}, WithOutput(rec.sink))
	if err == nil {
		t.Fatal("Create succeeded; want the onEnter failure")
	}
	if got, want := shownV(rec), []string{"b-out [b]", "a-out [a]"}; !slices.Equal(got, want) {
		t.Errorf("actions printed %q; want %q", got, want)
	}
}

// A value an onExit redacts sets no variable, but stays scrubbed from the
// output of the environments exited after it.
func TestEnvironmentLayers_ExitRedacts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}
	rec := &recordingSink{}
	s, err := newOutputTestManager(t).Create(context.Background(), &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{Name: "outer", OnExit: shEnvAction(`echo "hunter2 [${T-unset}]"`)},
			{Name: "inner", OnExit: shEnvAction("echo 'openjd_redacted_env: T=hunter2'")},
		},
	}, WithOutput(rec.sink))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.ExitEnvironments(context.Background(), nopLogger()); err != nil {
		t.Fatalf("ExitEnvironments: %v", err)
	}
	want := []string{"openjd_redacted_env: T=<redacted>", "<redacted> [unset]"}
	if got := rec.lines("stdout"); !slices.Equal(got, want) {
		t.Errorf("stdout lines = %q; want %q", got, want)
	}
}

// A redacted value set at entry stays scrubbed once its environment has exited.
func TestEnvironmentLayers_RedactionOutlivesLayer(t *testing.T) {
	s := &Session{}
	s.applyEnvOp(s.pushLayer(nil), openjd.EnvOp{
		Kind: openjd.EnvOpSet, Name: "T", Value: "hunter2", Raw: "hunter2", Redacted: true,
	})
	s.popLayer()
	if _, ok := s.ActionEnv(nil)["T"]; ok {
		t.Error("T is still set after its layer was removed")
	}
	if got, want := s.ScrubRedacted("x hunter2"), "x <redacted>"; got != want {
		t.Errorf("ScrubRedacted = %q; want %q", got, want)
	}
}

func TestActionEnv_ExtraBeatsEveryLayer(t *testing.T) {
	s := &Session{baseEnv: map[string]string{"V": "base"}}
	s.pushLayer(map[string]string{"V": "layer"})
	if got := s.ActionEnv(map[string]string{"V": "extra"})["V"]; got != "extra" {
		t.Errorf("V = %q; want extra", got)
	}
	if got := s.ActionEnv(nil)["V"]; got != "layer" {
		t.Errorf("V = %q after a call with extra; want layer", got)
	}
	if got := s.baseEnv["V"]; got != "base" {
		t.Errorf("base V = %q; want it unchanged", got)
	}
}

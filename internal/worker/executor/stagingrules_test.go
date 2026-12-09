// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestExecutor_StagingRulesSetHasPathMappingRules pins that when local staging
// writes its rules into the session's rules file, Session.HasPathMappingRules
// says so: the task and the environment's onExit, which run after staging,
// read "true" and find the staging rule in Session.PathMappingRulesFile, even
// though the assignment itself carried no path-mapping rules.
func TestExecutor_StagingRulesSetHasPathMappingRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	sh := func(script string) *protocol.Action {
		return &protocol.Action{Command: "/bin/sh", Args: []string{"-c", script}}
	}
	out := t.TempDir()
	input := filepath.Join(t.TempDir(), "in", "scene.ma")
	if err := os.MkdirAll(filepath.Dir(input), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte("scene"), 0o600); err != nil {
		t.Fatal(err)
	}

	msg := faultAssign(sh(
		"echo {{Session.HasPathMappingRules}} > " + filepath.Join(out, "task-has.txt") +
			" && cp {{Session.PathMappingRulesFile}} " + filepath.Join(out, "rules.json"),
	))
	msg.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}
	msg.Staging = []protocol.StageEntry{{Path: input, Direction: "IN"}}
	msg.Environments = []protocol.AssignEnvironment{{
		Name:   "env",
		OnExit: sh("echo {{Session.HasPathMappingRules}} > " + filepath.Join(out, "exit-has.txt")),
	}}

	e, rec := faultTestExecutor(t, Config{StagingDefaults: true, StagingScratchDir: t.TempDir()}, DiscardOutput{})
	if err := e.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if m := waitTerminal(t, rec); m.Status != "succeeded" {
		t.Fatalf("terminal = %q (%q), want succeeded", m.Status, m.Message)
	}

	// onExit runs when the session is cleaned up, after the terminal report.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(out, "exit-has.txt")); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	for _, f := range []string{"task-has.txt", "exit-has.txt"} {
		got, err := os.ReadFile(filepath.Join(out, f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if strings.TrimSpace(string(got)) != "true" {
			t.Errorf("%s: Session.HasPathMappingRules = %q, want true", f, strings.TrimSpace(string(got)))
		}
	}

	data, err := os.ReadFile(filepath.Join(out, "rules.json"))
	if err != nil {
		t.Fatalf("read rules.json: %v", err)
	}
	var doc struct {
		PathMappingRules []struct {
			SourcePath string `json:"source_path"`
		} `json:"path_mapping_rules"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("unmarshal rules file: %v — raw: %s", err, data)
	}
	if len(doc.PathMappingRules) == 0 {
		t.Fatalf("rules file has no rules, want the staging rule — raw: %s", data)
	}
}

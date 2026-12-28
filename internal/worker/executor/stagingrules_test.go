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
	out := t.TempDir()
	input := filepath.Join(t.TempDir(), "in", "scene.ma")
	if err := os.MkdirAll(filepath.Dir(input), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, []byte("scene"), 0o600); err != nil {
		t.Fatal(err)
	}

	msg := faultAssign(script(
		"echo {{Session.HasPathMappingRules}} > "+filepath.Join(out, "task-has.txt")+
			" && cp {{Session.PathMappingRulesFile}} "+filepath.Join(out, "rules.json"), "",
	))
	msg.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}
	msg.Staging = []protocol.StageEntry{{Path: input, Direction: "IN"}}
	msg.Environments = []protocol.AssignEnvironment{{
		Name:   "env",
		OnExit: script("echo {{Session.HasPathMappingRules}} > "+filepath.Join(out, "exit-has.txt"), ""),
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
		if _, err := os.Stat(filepath.Join(out, "exit-has.txt")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("onExit did not run within 10s")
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

// TestExecutor_StagedURISourceFormat pins the wiring from the assignment's EXPR
// flag to the label a staged URI source carries in the session's rules file, and
// to the matching that label selects: under EXPR a PATH value whose scheme and
// host differ in case from the staged source still maps to the scratch copy.
func TestExecutor_StagedURISourceFormat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	for _, tc := range []struct {
		name    string
		exprJob bool
		want    string
		value   string // the PATH parameter value, naming the staged source
	}{
		{"EXPR job", true, "URI", "S3://Bucket/scene.ma"},
		{"base job", false, "POSIX", "s3://bucket/scene.ma"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rulesFile := filepath.Join(t.TempDir(), "rules.json")
			valueFile := filepath.Join(t.TempDir(), "value.txt")
			msg := faultAssign(script(
				"cp {{Session.PathMappingRulesFile}} "+rulesFile+" && echo {{Param.Scene}} > "+valueFile, "",
			))
			msg.JobParameters = map[string]string{"Scene": tc.value}
			msg.JobParameterTypes = map[string]string{"Scene": "PATH"}
			msg.EXPR = tc.exprJob
			msg.PathDeliveries = []protocol.PathDelivery{
				{Kind: "stage_locally"}, {Kind: "swap_in_place"}, {Kind: "translation_file"},
			}
			msg.Staging = []protocol.StageEntry{{Path: "s3://bucket/scene.ma", Direction: "IN"}}

			// The sync command stands in for the S3 download.
			scratch := t.TempDir()
			e, rec := faultTestExecutor(t, Config{
				StagingScratchDir: scratch, StagingSyncCommand: "true {src} {dest}",
			}, DiscardOutput{})
			if err := e.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			if m := waitTerminal(t, rec); m.Status != "succeeded" {
				t.Fatalf("terminal = %q (%q), want succeeded", m.Status, m.Message)
			}

			data, err := os.ReadFile(rulesFile)
			if err != nil {
				t.Fatalf("read rules.json: %v", err)
			}
			if want := `"source_path_format": "` + tc.want + `"`; !strings.Contains(string(data), want) {
				t.Errorf("rules file lacks %s: %s", want, data)
			}
			value, err := os.ReadFile(valueFile)
			if err != nil {
				t.Fatalf("read value.txt: %v", err)
			}
			if !strings.HasPrefix(string(value), scratch) {
				t.Errorf("Param.Scene = %q, want the staged copy under %s", value, scratch)
			}
		})
	}
}

// apply_path_mapping sees the rules Param is mapped with and the session's rules
// file lists, so a template that maps a raw path itself opens the staged copy.
func TestExecutor_ApplyPathMappingUsesStagingRules(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	input := filepath.Join(t.TempDir(), "scene.ma")
	if err := os.WriteFile(input, []byte("scene"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "mapped.txt")
	msg := faultAssign(script("echo {{ apply_path_mapping(RawParam.Scene) }} > "+out, ""))
	msg.EXPR = true
	msg.JobParameters = map[string]string{"Scene": input}
	msg.JobParameterTypes = map[string]string{"Scene": "PATH"}
	msg.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}
	msg.Staging = []protocol.StageEntry{{Path: input, Direction: "IN"}}

	scratch := t.TempDir()
	e, rec := faultTestExecutor(t, Config{StagingDefaults: true, StagingScratchDir: scratch}, DiscardOutput{})
	if err := e.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if m := waitTerminal(t, rec); m.Status != "succeeded" {
		t.Fatalf("terminal = %q (%q), want succeeded", m.Status, m.Message)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), scratch) {
		t.Errorf("mapped path = %q, want the staged copy under %s", got, scratch)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	workerconfig "github.com/uberware/sqi/internal/worker/config"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/pathmap"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestCreate_WritesPathMappingFileAndExposesSessionVars verifies that when an
// assignment carries path-mapping rules, session creation writes the conformant
// pathmapping-1.0 file and that an environment onEnter action can resolve both
// {{Session.HasPathMappingRules}} (→ "true") and {{Session.PathMappingRulesFile}}
// (→ the absolute path of the written file, which exists and contains the
// conformant envelope).
func TestCreate_WritesPathMappingFileAndExposesSessionVars(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}

	dataDir := t.TempDir()
	mgr := NewManager(filepath.Join(dataDir, "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())

	msg := &protocol.AssignMsg{
		JobID: "j",
		PathMap: []protocol.PathMapRule{
			{SourcePathFormat: "POSIX", SourcePath: "/nfs/projects", DestinationPath: "/mnt/nas/projects"},
		},
		Environments: []protocol.AssignEnvironment{
			{
				Name: "env-a",
				OnEnter: &protocol.Action{
					Command: "sh",
					Args: []string{
						"-c",
						"echo {{Session.HasPathMappingRules}} > has.txt; " +
							"echo {{Session.PathMappingRulesFile}} > file.txt",
					},
				},
			},
		},
	}

	s, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Session.HasPathMappingRules resolved to "true".
	has, err := os.ReadFile(filepath.Join(s.WorkDir, "has.txt"))
	if err != nil {
		t.Fatalf("read has.txt: %v", err)
	}
	if strings.TrimSpace(string(has)) != "true" {
		t.Errorf("Session.HasPathMappingRules resolved to %q; want %q", strings.TrimSpace(string(has)), "true")
	}

	// Session.PathMappingRulesFile resolved to the written file's absolute path.
	fileBytes, err := os.ReadFile(filepath.Join(s.WorkDir, "file.txt"))
	if err != nil {
		t.Fatalf("read file.txt: %v", err)
	}
	resolvedPath := strings.TrimSpace(string(fileBytes))
	wantPath := filepath.Join(s.WorkDir, pathmap.PathMappingFileName)
	if resolvedPath != wantPath {
		t.Errorf("Session.PathMappingRulesFile = %q; want %q", resolvedPath, wantPath)
	}
	if resolvedPath != s.PathMappingRulesFile() {
		t.Errorf("resolved path %q != Session.PathMappingRulesFile() %q", resolvedPath, s.PathMappingRulesFile())
	}
	if !s.HasPathMappingRules() {
		t.Error("HasPathMappingRules() = false; want true")
	}

	// The file at that path must exist and contain the conformant envelope.
	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		t.Fatalf("path-mapping file does not exist at resolved path: %v", err)
	}
	var doc struct {
		Version          string `json:"version"`
		PathMappingRules []struct {
			SourcePathFormat string `json:"source_path_format"`
			SourcePath       string `json:"source_path"`
			DestinationPath  string `json:"destination_path"`
		} `json:"path_mapping_rules"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("unmarshal path-mapping file: %v — raw: %s", err, data)
	}
	if doc.Version != "pathmapping-1.0" {
		t.Errorf("version = %q; want %q", doc.Version, "pathmapping-1.0")
	}
	if len(doc.PathMappingRules) != 1 {
		t.Fatalf("rules len = %d; want 1", len(doc.PathMappingRules))
	}
	r := doc.PathMappingRules[0]
	if r.SourcePathFormat != "POSIX" || r.SourcePath != "/nfs/projects" || r.DestinationPath != "/mnt/nas/projects" {
		t.Errorf("rule = %+v; want {POSIX /nfs/projects /mnt/nas/projects}", r)
	}
}

// TestCreate_NoPathMapWritesEmptyRulesFile verifies that when an assignment
// carries no path-mapping rules, {{Session.HasPathMappingRules}} resolves to
// "false" and {{Session.PathMappingRulesFile}} names a written file holding an
// empty rule list, since §7.3 defines the variable for every session.
func TestCreate_NoPathMapWritesEmptyRulesFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX shell commands")
	}

	dataDir := t.TempDir()
	mgr := NewManager(filepath.Join(dataDir, "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())

	msg := &protocol.AssignMsg{
		JobID: "j",
		Environments: []protocol.AssignEnvironment{
			{
				Name: "env-a",
				OnEnter: &protocol.Action{
					Command: "sh",
					Args: []string{
						"-c",
						"echo {{Session.HasPathMappingRules}} > has.txt; echo {{Session.PathMappingRulesFile}} > file.txt",
					},
				},
			},
		},
	}

	s, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	has, err := os.ReadFile(filepath.Join(s.WorkDir, "has.txt"))
	if err != nil {
		t.Fatalf("read has.txt: %v", err)
	}
	if strings.TrimSpace(string(has)) != "false" {
		t.Errorf("Session.HasPathMappingRules resolved to %q; want %q", strings.TrimSpace(string(has)), "false")
	}
	if s.HasPathMappingRules() {
		t.Error("HasPathMappingRules() = true; want false")
	}

	wantPath := filepath.Join(s.WorkDir, pathmap.PathMappingFileName)
	file, err := os.ReadFile(filepath.Join(s.WorkDir, "file.txt"))
	if err != nil {
		t.Fatalf("read file.txt: %v", err)
	}
	if got := strings.TrimSpace(string(file)); got != wantPath {
		t.Errorf("Session.PathMappingRulesFile resolved to %q; want %q", got, wantPath)
	}
	if s.PathMappingRulesFile() != wantPath {
		t.Errorf("PathMappingRulesFile() = %q; want %q", s.PathMappingRulesFile(), wantPath)
	}

	data, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read path-mapping file: %v", err)
	}
	var doc struct {
		Version          string            `json:"version"`
		PathMappingRules []json.RawMessage `json:"path_mapping_rules"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("unmarshal path-mapping file: %v — raw: %s", err, data)
	}
	if doc.Version != pathmap.PathMappingVersion {
		t.Errorf("version = %q; want %q", doc.Version, pathmap.PathMappingVersion)
	}
	if doc.PathMappingRules == nil || len(doc.PathMappingRules) != 0 {
		t.Errorf("path_mapping_rules = %s; want an empty list", data)
	}
}

// TestCreate_NoTranslationFileWhenDeliveryDisabled verifies that when an
// assignment carries path-mapping rules but the PathDeliveries set does not
// include the "translation_file" delivery, no path_mapping.json is written and
// HasPathMappingRules returns false.
func TestCreate_NoTranslationFileWhenDeliveryDisabled(t *testing.T) {
	// PathMap present, but deliveries omit translation_file -> no file written.
	dataDir := t.TempDir()
	mgr := NewManager(filepath.Join(dataDir, "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
	msg := &protocol.AssignMsg{
		JobID:  "job1",
		TaskID: "task1",
		PathMap: []protocol.PathMapRule{
			{SourcePath: "/projects", DestinationPath: "/mnt/cloud", SourcePathFormat: "POSIX"},
		},
		PathDeliveries: []protocol.PathDelivery{{Kind: "swap_in_place"}}, // no translation_file
		OnRun:          &protocol.Action{Command: "true"},
	}
	sess, err := mgr.Create(context.Background(), msg)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess.HasPathMappingRules() {
		t.Error("HasPathMappingRules = true, want false (delivery disabled)")
	}
	if _, statErr := os.Stat(filepath.Join(sess.WorkDir, "path_mapping.json")); statErr == nil {
		t.Error("path_mapping.json written despite delivery disabled")
	}
}

// TestCreate_PathMappingRulesFileReferenceFailsWithoutFile verifies that when
// the assignment's path deliveries leave out the translation file, an env
// action referencing {{Session.PathMappingRulesFile}} fails session creation
// cleanly (no file is written, so the variable is absent rather than
// resolving to an empty path).
func TestCreate_PathMappingRulesFileReferenceFailsWithoutFile(t *testing.T) {
	dataDir := t.TempDir()
	mgr := NewManager(filepath.Join(dataDir, "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())

	msg := &protocol.AssignMsg{
		JobID:          "j",
		PathMap:        []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: "/a", DestinationPath: "/b"}},
		PathDeliveries: []protocol.PathDelivery{{Kind: "swap_in_place"}},
		Environments: []protocol.AssignEnvironment{
			{
				Name: "env-a",
				OnEnter: &protocol.Action{
					Command: "sh",
					Args:    []string{"-c", "echo {{Session.PathMappingRulesFile}}"},
				},
			},
		},
	}

	s, err := mgr.Create(context.Background(), msg)
	if err == nil {
		t.Fatal("Create: want error for PathMappingRulesFile reference without a file; got nil")
	}
	if s != nil {
		t.Errorf("Create must return nil session on error; got %+v", s)
	}
	if !strings.Contains(err.Error(), "Session.PathMappingRulesFile") {
		t.Errorf("error = %q; want it to name %q", err.Error(), "Session.PathMappingRulesFile")
	}
}

// TestReplacePathMappingRules pins the session as the gate for rewriting the
// rules file: it rewrites the file and sets HasPathMappingRules only when the
// session has a rules file, which it has only while the translation-file
// delivery is on.
func TestReplacePathMappingRules(t *testing.T) {
	staged := []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: "/projects", DestinationPath: "/scratch/projects"}}
	tests := []struct {
		name       string
		deliveries []protocol.PathDelivery
		wantFile   bool
	}{
		{"translation file on", []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "translation_file"}}, true},
		{"translation file off", []protocol.PathDelivery{{Kind: "stage_locally"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
			sess, err := mgr.Create(context.Background(), &protocol.AssignMsg{
				JobID: "job1", TaskID: "task1", PathDeliveries: tc.deliveries,
				OnRun: &protocol.Action{Command: "true"},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			if sess.HasPathMappingRules() {
				t.Fatal("HasPathMappingRules = true before any rules were added")
			}
			if err := sess.ReplacePathMappingRules(staged); err != nil {
				t.Fatalf("ReplacePathMappingRules: %v", err)
			}
			if got := sess.HasPathMappingRules(); got != tc.wantFile {
				t.Errorf("HasPathMappingRules = %v; want %v", got, tc.wantFile)
			}
			data, err := os.ReadFile(filepath.Join(sess.WorkDir, pathmap.PathMappingFileName))
			if !tc.wantFile {
				if err == nil {
					t.Errorf("rules file written with the translation file off: %s", data)
				}
				return
			}
			if err != nil {
				t.Fatalf("read rules file: %v", err)
			}
			if !strings.Contains(string(data), `"/scratch/projects"`) {
				t.Errorf("rules file does not hold the staging rule: %s", data)
			}
		})
	}
}

// TestCreate_EnvVariablesMapPathParamsWithSwapInPlace pins that an
// environment's variable values see PATH job parameters mapped when the
// swap_in_place delivery is on, for base-spec and EXPR jobs, and unmapped when
// it is off. RawParam always keeps the submitted text.
func TestCreate_EnvVariablesMapPathParamsWithSwapInPlace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX-style path rules")
	}
	swap := []protocol.PathDelivery{{Kind: "swap_in_place"}, {Kind: "translation_file"}}
	noSwap := []protocol.PathDelivery{{Kind: "translation_file"}}
	tests := []struct {
		name       string
		exprJob    bool
		deliveries []protocol.PathDelivery
		wantIn     string
	}{
		{"base spec with swap_in_place", false, swap, "/mapped/in"},
		{"base spec without swap_in_place", false, noSwap, "/original/in"},
		{"EXPR with swap_in_place", true, swap, "/mapped/in"},
		{"EXPR without swap_in_place", true, noSwap, "/original/in"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(filepath.Join(t.TempDir(), "sessions"), false, isolation.NewFake(nil), workerconfig.IsolationConfig{}, fmtres.ExprLimits{}, nopLogger())
			sess, err := mgr.Create(context.Background(), &protocol.AssignMsg{
				JobID: "job1", TaskID: "task1", EXPR: tc.exprJob,
				PathMap:           []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: "/original", DestinationPath: "/mapped"}},
				PathDeliveries:    tc.deliveries,
				JobParameters:     map[string]string{"In": "/original/in", "Label": "/original/label"},
				JobParameterTypes: map[string]string{"In": "PATH", "Label": "STRING"},
				Environments: []protocol.AssignEnvironment{{
					Name:      "env-a",
					Variables: map[string]string{"IN": "{{Param.In}}", "RAW": "{{RawParam.In}}", "LABEL": "{{Param.Label}}"},
				}},
				OnRun: &protocol.Action{Command: "true"},
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			env := sess.ActionEnv(nil)
			want := map[string]string{"IN": tc.wantIn, "RAW": "/original/in", "LABEL": "/original/label"}
			for k, w := range want {
				if env[k] != w {
					t.Errorf("%s = %q, want %q", k, env[k], w)
				}
			}
		})
	}
}

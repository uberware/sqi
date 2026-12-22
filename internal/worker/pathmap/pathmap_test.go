// SPDX-License-Identifier: AGPL-3.0-or-later

package pathmap_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/worker/pathmap"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// ── Parse / validation ────────────────────────────────────────────────────────

// TestParse_empty verifies that an empty rule slice is accepted and produces
// an empty Lookup.
func TestParse_empty(t *testing.T) {
	l, err := pathmap.Parse(nil)
	if err != nil {
		t.Fatalf("Parse(nil): unexpected error: %v", err)
	}
	if l == nil {
		t.Fatal("Parse(nil): returned nil Lookup")
	}
	if l.Len() != 0 {
		t.Errorf("Len() = %d; want 0", l.Len())
	}
}

// TestParse_valid verifies that a fully-populated rule slice parses without
// error.
func TestParse_valid(t *testing.T) {
	rules := []protocol.PathMapRule{
		{SourcePath: "/nfs/projects", DestinationPath: "/mnt/nas/projects"},
		{SourcePath: "s3://bucket/assets", DestinationPath: "/mnt/s3/assets"},
	}
	l, err := pathmap.Parse(rules)
	if err != nil {
		t.Fatalf("Parse: unexpected error: %v", err)
	}
	if l.Len() != 2 {
		t.Errorf("Len() = %d; want 2", l.Len())
	}
}

// TestParse_emptyDestinationPath verifies that a rule with an empty
// DestinationPath causes Parse to return an error identifying the offending
// source path.
func TestParse_emptyDestinationPath(t *testing.T) {
	tests := []struct {
		name    string
		rules   []protocol.PathMapRule
		wantSrc string // expected to appear in the error message
	}{
		{
			name: "single empty destination",
			rules: []protocol.PathMapRule{
				{SourcePath: "/nfs/projects", DestinationPath: ""},
			},
			wantSrc: "/nfs/projects",
		},
		{
			name: "second rule empty destination",
			rules: []protocol.PathMapRule{
				{SourcePath: "/nfs/projects", DestinationPath: "/mnt/nas/projects"},
				{SourcePath: "s3://bucket/assets", DestinationPath: ""},
			},
			wantSrc: "s3://bucket/assets",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l, err := pathmap.Parse(tc.rules)
			if err == nil {
				t.Fatal("Parse: expected error for empty DestinationPath; got nil")
			}
			if l != nil {
				t.Error("Parse: returned non-nil Lookup alongside error")
			}
			if tc.wantSrc != "" {
				if !strings.Contains(err.Error(), tc.wantSrc) {
					t.Errorf("error %q does not mention the offending source path %q", err.Error(), tc.wantSrc)
				}
			}
		})
	}
}

// TestParse_validatesSourcePathNotFormat verifies that validation keys on
// SourcePath, not SourcePathFormat: a rule that carries only a
// format enum but no SourcePath is a no-op and must not error, while a rule with
// a SourcePath but no DestinationPath must error and name the SourcePath.
func TestParse_validatesSourcePathNotFormat(t *testing.T) {
	t.Run("format set but empty source path is accepted", func(t *testing.T) {
		// A format enum without a source path carries no mapping; must not error.
		rules := []protocol.PathMapRule{
			{SourcePathFormat: "POSIX", SourcePath: "", DestinationPath: ""},
		}
		if _, err := pathmap.Parse(rules); err != nil {
			t.Fatalf("Parse: unexpected error for format-only rule: %v", err)
		}
	})

	t.Run("source path without destination errors naming the source", func(t *testing.T) {
		rules := []protocol.PathMapRule{
			{SourcePathFormat: "POSIX", SourcePath: "/nfs/projects", DestinationPath: ""},
		}
		_, err := pathmap.Parse(rules)
		if err == nil {
			t.Fatal("Parse: expected error for source path with empty destination; got nil")
		}
		if !strings.Contains(err.Error(), "/nfs/projects") {
			t.Errorf("error %q does not name the offending source path %q", err.Error(), "/nfs/projects")
		}
		if strings.Contains(err.Error(), "POSIX") {
			t.Errorf("error %q should not reference the format enum %q", err.Error(), "POSIX")
		}
	})
}

// TestParse_bothFieldsEmpty verifies that a rule with both SourcePath
// and DestinationPath empty is accepted by Parse: the empty DestinationPath is
// not treated as an error because the source is also empty, so the rule
// carries no mapping.
func TestParse_bothFieldsEmpty(t *testing.T) {
	rules := []protocol.PathMapRule{
		{SourcePath: "", DestinationPath: ""},
	}
	l, err := pathmap.Parse(rules)
	if err != nil {
		t.Fatalf("Parse: unexpected error for both-empty rule: %v", err)
	}
	if l.Len() != 1 {
		t.Errorf("Len = %d, want 1", l.Len())
	}
}

// TestLookup_Rules returns the parsed rules in order, and nil for a nil Lookup.
func TestLookup_Rules(t *testing.T) {
	rules := []protocol.PathMapRule{
		{SourcePathFormat: "POSIX", SourcePath: "/b", DestinationPath: "/y"},
		{SourcePathFormat: "POSIX", SourcePath: "/a", DestinationPath: "/x"},
	}
	l, err := pathmap.Parse(rules)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := l.Rules(); !reflect.DeepEqual(got, rules) {
		t.Errorf("Rules = %v, want %v", got, rules)
	}
	var nilLookup *pathmap.Lookup
	if got := nilLookup.Rules(); got != nil {
		t.Errorf("nil Lookup Rules = %v, want nil", got)
	}
}

// ── WritePathMappingFile ──────────────────────────────────────────────────────

// TestWritePathMappingFile verifies that the JSON file is created with the
// correct content and that an empty rules slice produces no file.
func TestWritePathMappingFile(t *testing.T) {
	t.Run("writes conformant pathmapping-1.0 envelope", func(t *testing.T) {
		dir := t.TempDir()
		rules := []protocol.PathMapRule{
			{SourcePathFormat: "POSIX", SourcePath: "/nfs/projects", DestinationPath: "/mnt/nas/projects"},
			{SourcePathFormat: "WINDOWS", SourcePath: `C:\assets`, DestinationPath: "/mnt/s3/assets"},
		}
		if err := pathmap.WritePathMappingFile(dir, rules); err != nil {
			t.Fatalf("WritePathMappingFile: %v", err)
		}
		path := filepath.Join(dir, pathmap.PathMappingFileName)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read file: %v", err)
		}
		// Decode and verify the OpenJD pathmapping-1.0 envelope: a top-level
		// object with "version" and "path_mapping_rules".
		type entry struct {
			SourcePathFormat string `json:"source_path_format"`
			SourcePath       string `json:"source_path"`
			DestinationPath  string `json:"destination_path"`
		}
		type doc struct {
			Version          string  `json:"version"`
			PathMappingRules []entry `json:"path_mapping_rules"`
		}
		var got doc
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatalf("unmarshal: %v — raw: %s", err, data)
		}
		if got.Version != pathmap.PathMappingVersion {
			t.Errorf("version = %q; want %q", got.Version, pathmap.PathMappingVersion)
		}
		if got.Version != "pathmapping-1.0" {
			t.Errorf("version = %q; want literal %q", got.Version, "pathmapping-1.0")
		}
		if len(got.PathMappingRules) != 2 {
			t.Fatalf("rules len = %d; want 2", len(got.PathMappingRules))
		}
		want := []entry{
			{SourcePathFormat: "POSIX", SourcePath: "/nfs/projects", DestinationPath: "/mnt/nas/projects"},
			{SourcePathFormat: "WINDOWS", SourcePath: `C:\assets`, DestinationPath: "/mnt/s3/assets"},
		}
		for i, w := range want {
			g := got.PathMappingRules[i]
			if g != w {
				t.Errorf("rule[%d] = %+v; want %+v", i, g, w)
			}
		}
	})

	t.Run("empty rules writes an empty list", func(t *testing.T) {
		dir := t.TempDir()
		if err := pathmap.WritePathMappingFile(dir, nil); err != nil {
			t.Fatalf("WritePathMappingFile(nil): %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, pathmap.PathMappingFileName))
		if err != nil {
			t.Fatalf("read path-mapping file: %v", err)
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("unmarshal: %v — raw: %s", err, data)
		}
		if doc["version"] != pathmap.PathMappingVersion {
			t.Errorf("version = %v; want %q", doc["version"], pathmap.PathMappingVersion)
		}
		if rules, ok := doc["path_mapping_rules"].([]any); !ok || len(rules) != 0 {
			t.Errorf("path_mapping_rules = %v; want an empty list — raw: %s", doc["path_mapping_rules"], data)
		}
	})

	t.Run("single rule", func(t *testing.T) {
		dir := t.TempDir()
		rules := []protocol.PathMapRule{
			{SourcePath: "/source", DestinationPath: "/dest"},
		}
		if err := pathmap.WritePathMappingFile(dir, rules); err != nil {
			t.Fatalf("WritePathMappingFile: %v", err)
		}
		path := filepath.Join(dir, pathmap.PathMappingFileName)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("file not created: %v", err)
		}
	})

	t.Run("invalid directory returns error", func(t *testing.T) {
		rules := []protocol.PathMapRule{
			{SourcePath: "/src", DestinationPath: "/dst"},
		}
		err := pathmap.WritePathMappingFile("/nonexistent/no/such/dir", rules)
		if err == nil {
			t.Error("expected error writing to nonexistent directory; got nil")
		}
	})
}

// ── CommandFlags ──────────────────────────────────────────────────────────────

func TestLookup_CommandFlags(t *testing.T) {
	l, err := pathmap.NewLookup([]protocol.PathMapRule{
		{SourcePath: "/projects", DestinationPath: "/mnt/cloud"},
		{SourcePath: "/assets", DestinationPath: "/mnt/assets"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := l.CommandFlags("--remap {src}={dest}")
	want := []string{"--remap /projects=/mnt/cloud", "--remap /assets=/mnt/assets"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CommandFlags = %v, want %v", got, want)
	}
}

func TestLookup_CommandFlags_SkipsEmptySource(t *testing.T) {
	l, err := pathmap.NewLookup([]protocol.PathMapRule{{SourcePath: "", DestinationPath: "/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := l.CommandFlags("{src}={dest}"); len(got) != 0 {
		t.Errorf("CommandFlags = %v, want empty", got)
	}
}

// ── EnvValue ──────────────────────────────────────────────────────────────────

func TestLookup_EnvValue(t *testing.T) {
	l, err := pathmap.NewLookup([]protocol.PathMapRule{
		{SourcePath: "/projects", DestinationPath: "/mnt/cloud"},
		{SourcePath: "/assets", DestinationPath: "/mnt/assets"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "/projects=/mnt/cloud" + string(os.PathListSeparator) + "/assets=/mnt/assets"
	if got := l.EnvValue(); got != want {
		t.Errorf("EnvValue = %q, want %q", got, want)
	}
}

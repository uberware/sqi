// SPDX-License-Identifier: AGPL-3.0-or-later

package presetgen_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/fsutil"
	"github.com/uberware/sqi/internal/presetgen"
	"github.com/uberware/sqi/internal/presetlib"
)

const presetsDir = "../../presets/sqi"

func TestBuild(t *testing.T) {
	got, err := presetgen.Build(presetsDir, "sqi")
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	// Every preset, sorted by name.
	want := []string{
		"3delight-render",
		"3dsmax-render",
		"after-effects-queue-render",
		"after-effects-render",
		"arnold-kick-render",
		"arnold-kick-tile-render",
		"blender-batch-render",
		"blender-view-layer-render",
		"cinema4d-render",
		"cinema4d-take-render",
		"ffmpeg-segment-transcode-bash",
		"ffmpeg-segment-transcode-expr",
		"ffmpeg-segment-transcode-powershell",
		"ffmpeg-sequence-encode",
		"ffmpeg-transcode",
		"fusion-render",
		"fusion-saver-render",
		"houdini-rop-render",
		"husk-usd-render",
		"hython-script",
		"katana-render",
		"keyshot-render",
		"keyshot-studio-render",
		"mantra-render",
		"maya-layer-render",
		"maya-scene-render",
		"mistika-boutique-render",
		"mistika-vr-render",
		"mistika-workflows-render",
		"modo-pass-group-render",
		"modo-render",
		"nuke-script-render",
		"nuke-write-render",
		"oiiotool-process",
		"prman-render",
		"redshift-standalone-render",
		"silhouette-render",
		"silhouette-render-all",
		"unreal-mrq-job-render",
		"unreal-mrq-queue-render",
		"unreal-mrq-shot-render",
		"usdrecord-render",
		"vray-standalone-render",
		"vred-render",
		"vred-viewpoint-render",
	}
	names := make([]string, len(got))
	for i, g := range got {
		names[i] = g.Entry.Name
	}
	if !slices.Equal(names, want) {
		t.Fatalf("published presets = %v, want %v", names, want)
	}

	// Look up by name: other presets sort ahead of it.
	i := slices.IndexFunc(got, func(p presetgen.Generated) bool { return p.Entry.Name == "blender-batch-render" })
	if i < 0 {
		t.Fatal("blender-batch-render not published")
	}
	blender := got[i]
	if blender.Entry.Title != "Blender Batch Render" {
		t.Errorf("title = %q, want Blender Batch Render", blender.Entry.Title)
	}
	if blender.Entry.Category != "Rendering" {
		t.Errorf("category = %q, want Rendering", blender.Entry.Category)
	}
	const wantPath = "sqi/blender-batch-render/1.0.0.yaml"
	if blender.Entry.Definition != wantPath {
		t.Errorf("definition = %q, want %s", blender.Entry.Definition, wantPath)
	}
	if blender.Path != wantPath {
		t.Errorf("path = %q, want %s", blender.Path, wantPath)
	}
	for _, g := range got {
		want := ""
		if g.Entry.Name == "redshift-standalone-render" {
			want = "0.7.0"
		}
		if g.Entry.MinSqiVersion != want {
			t.Errorf("%s: min_sqi_version = %q, want %q", g.Entry.Name, g.Entry.MinSqiVersion, want)
		}
	}

	// SHA-256 must match the raw file bytes exactly (integrity guarantee).
	raw, err := os.ReadFile(filepath.Join(presetsDir, "blender-batch-render.yaml"))
	if err != nil {
		t.Fatalf("read preset: %v", err)
	}
	sum := sha256.Sum256(raw)
	if blender.Entry.Sha256 != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 = %q, want %q", blender.Entry.Sha256, hex.EncodeToString(sum[:]))
	}
	if string(blender.Data) != string(raw) {
		t.Error("published Data does not equal the raw preset file bytes")
	}
}

func TestBuildRejectsBadPresets(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(presetsDir, "blender-batch-render.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const version = `version: 1.0.0`
	if !strings.Contains(string(raw), version) {
		t.Fatalf("preset does not contain %q", version)
	}
	for name, replacement := range map[string]string{
		"short version": `version: "1.0"`,
		"short minimum": version + "\n" + `min_sqi_version: "0.7"`,
		// Ignoring it would publish the preset with no minimum at all.
		"misspelled minimum": version + "\n" + `min_sqi_verson: 0.7.0`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite(t, filepath.Join(dir, "p.yaml"), strings.Replace(string(raw), version, replacement, 1))
			_, err := presetgen.Build(dir, "sqi")
			if err == nil || !strings.Contains(err.Error(), "p.yaml") {
				t.Fatalf("Build error = %v, want one naming p.yaml", err)
			}
		})
	}
}

func TestMerge(t *testing.T) {
	entry := func(name, version, sum string) presetlib.IndexEntry {
		return presetlib.IndexEntry{
			Name: name, Version: version, Sha256: sum,
			Definition: "sqi/" + name + "/" + version + ".yaml",
		}
	}
	foreign := presetlib.IndexEntry{Name: "community-thing", Definition: "community/thing.yaml", Sha256: "aa"}
	tests := []struct {
		name      string
		existing  []presetlib.IndexEntry
		generated []presetlib.IndexEntry
		want      []presetlib.IndexEntry
		wantErr   error
	}{
		{
			name:      "empty existing",
			generated: []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
			want:      []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
		},
		{
			name:      "new version is added and the old one kept",
			existing:  []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
			generated: []presetlib.IndexEntry{entry("x", "1.1.0", "b")},
			want:      []presetlib.IndexEntry{entry("x", "1.0.0", "a"), entry("x", "1.1.0", "b")},
		},
		{
			name:      "identical changes nothing",
			existing:  []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
			generated: []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
			want:      []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
		},
		{
			name:      "same version, different bytes",
			existing:  []presetlib.IndexEntry{entry("x", "1.0.0", "a")},
			generated: []presetlib.IndexEntry{entry("x", "1.0.0", "b")},
			wantErr:   presetgen.ErrVersionNotBumped,
		},
		{
			name:      "lower version",
			existing:  []presetlib.IndexEntry{entry("x", "1.1.0", "a")},
			generated: []presetlib.IndexEntry{entry("x", "1.0.0", "b")},
			wantErr:   presetgen.ErrVersionLowered,
		},
		{
			name:      "name published by another namespace",
			existing:  []presetlib.IndexEntry{foreign},
			generated: []presetlib.IndexEntry{entry("community-thing", "1.0.0", "b")},
			wantErr:   presetgen.ErrNameTaken,
		},
		{
			name:      "one name in two source files",
			generated: []presetlib.IndexEntry{entry("x", "1.0.0", "a"), entry("x", "1.0.0", "b")},
			wantErr:   presetgen.ErrNameTaken,
		},
		{
			name:      "removed name is dropped, foreign entry kept",
			existing:  []presetlib.IndexEntry{foreign, entry("stale", "1.0.0", "bb")},
			generated: []presetlib.IndexEntry{entry("blender", "1.0.0", "c")},
			want:      []presetlib.IndexEntry{entry("blender", "1.0.0", "c"), foreign},
		},
		{
			name:      "versions sort numerically",
			existing:  []presetlib.IndexEntry{entry("x", "1.9.0", "a")},
			generated: []presetlib.IndexEntry{entry("x", "1.10.0", "b")},
			want:      []presetlib.IndexEntry{entry("x", "1.9.0", "a"), entry("x", "1.10.0", "b")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			generated := make([]presetgen.Generated, len(tc.generated))
			for i, e := range tc.generated {
				generated[i] = presetgen.Generated{Entry: e, Path: e.Definition}
			}
			idx, err := presetgen.Merge(presetgen.Index{Presets: tc.existing}, generated, "sqi")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Merge error = %v, want %v", err, tc.wantErr)
			}
			if !slices.Equal(idx.Presets, tc.want) {
				t.Errorf("merged = %+v, want %+v", idx.Presets, tc.want)
			}
		})
	}
}

func TestPublish(t *testing.T) {
	out := t.TempDir()
	mustMkdir(t, filepath.Join(out, "sqi"))
	mustMkdir(t, filepath.Join(out, "v2", "community"))
	mustMkdir(t, filepath.Join(out, "v2", "sqi", "blender-batch-render"))
	mustMkdir(t, filepath.Join(out, "v2", "sqi", "gone"))
	const rootIndex = `{"presets":[]}`
	mustWrite(t, filepath.Join(out, "index.json"), rootIndex)
	mustWrite(t, filepath.Join(out, "sqi", "old.yaml"), "old")
	mustWrite(t, filepath.Join(out, "v2", "community", "thing.yaml"), "x")
	mustWrite(t, filepath.Join(out, "v2", "sqi", "blender-batch-render", "0.9.0.yaml"), "older")
	mustWrite(t, filepath.Join(out, "v2", "sqi", "gone", "1.0.0.yaml"), "gone")
	// A product name may hold one "/".
	mustMkdir(t, filepath.Join(out, "v2", "sqi", "studio", "gone"))
	mustWrite(t, filepath.Join(out, "v2", "sqi", "studio", "gone", "1.0.0.yaml"), "gone")
	mustWrite(t, filepath.Join(out, "v2", "index.json"), `{"presets":[
		{"name":"community-thing","definition":"community/thing.yaml","sha256":"aa"},
		{"name":"blender-batch-render","version":"0.9.0","definition":"sqi/blender-batch-render/0.9.0.yaml","sha256":"bb"},
		{"name":"gone","version":"1.0.0","definition":"sqi/gone/1.0.0.yaml","sha256":"cc"},
		{"name":"studio/gone","version":"1.0.0","definition":"sqi/studio/gone/1.0.0.yaml","sha256":"dd"}]}`)

	if err := presetgen.Publish(presetsDir, out, "sqi"); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	for file, want := range map[string]string{
		"index.json":                             rootIndex,
		"sqi/old.yaml":                           "old",
		"v2/community/thing.yaml":                "x",
		"v2/sqi/blender-batch-render/0.9.0.yaml": "older",
	} {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(file)))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want it unchanged", file, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "v2", "sqi", "gone")); !os.IsNotExist(err) {
		t.Error("removed preset's folder should be gone")
	}
	if _, err := os.Stat(filepath.Join(out, "v2", "sqi", "studio")); !os.IsNotExist(err) {
		t.Error("removed namespaced preset's folders should be gone")
	}
	if _, err := os.Stat(filepath.Join(out, "v2", "sqi", "blender-batch-render", "1.0.0.yaml")); err != nil {
		t.Errorf("new version not published: %v", err)
	}

	var idx presetgen.Index
	data, err := os.ReadFile(filepath.Join(out, "v2", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("parse published index: %v", err)
	}
	var versions []string
	for _, e := range idx.Presets {
		switch e.Name {
		case "blender-batch-render":
			versions = append(versions, e.Version)
		case "gone":
			t.Error("published index kept the removed preset")
		}
	}
	if want := []string{"0.9.0", "1.0.0"}; !slices.Equal(versions, want) {
		t.Errorf("blender versions = %v, want %v", versions, want)
	}
}

func TestPublishTwiceChangesNothing(t *testing.T) {
	out := t.TempDir()
	if err := presetgen.Publish(presetsDir, out, "sqi"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	first := snapshot(t, out)
	if err := presetgen.Publish(presetsDir, out, "sqi"); err != nil {
		t.Fatalf("second Publish: %v", err)
	}
	if !maps.Equal(first, snapshot(t, out)) {
		t.Error("a second publish changed the library")
	}
}

func TestPublishFailureWritesNothing(t *testing.T) {
	out := t.TempDir()
	mustMkdir(t, filepath.Join(out, "v2", "sqi", "blender-batch-render"))
	mustWrite(t, filepath.Join(out, "v2", "sqi", "blender-batch-render", "1.0.0.yaml"), "published")
	mustWrite(t, filepath.Join(out, "v2", "index.json"), `{"presets":[{"name":"blender-batch-render",`+
		`"version":"1.0.0","definition":"sqi/blender-batch-render/1.0.0.yaml","sha256":"wrong"}]}`)
	before := snapshot(t, out)
	if err := presetgen.Publish(presetsDir, out, "sqi"); !errors.Is(err, presetgen.ErrVersionNotBumped) {
		t.Fatalf("Publish error = %v, want ErrVersionNotBumped", err)
	}
	if !maps.Equal(before, snapshot(t, out)) {
		t.Error("a failed publish changed the library")
	}
}

// snapshot maps every file under dir to its contents.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || fsutil.IsAppleDouble(d.Name()) {
			return err
		}
		data, err := os.ReadFile(p)
		files[p] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The index is read from disk, so a definition path in it must not be able to
// direct a removal outside the namespace.
func TestPublishRemovesNothingOutsideItsNamespace(t *testing.T) {
	out := t.TempDir()
	mustMkdir(t, filepath.Join(out, "v2", "sqi"))
	files := []string{filepath.Join(out, "outside"), filepath.Join(out, "v2", "other")}
	// A backslash separates folders on Windows.
	if runtime.GOOS != "windows" {
		files = append(files, filepath.Join(out, "v2", "sqi", `..\..\outside`))
	}
	for _, f := range files {
		mustWrite(t, f, "x")
	}
	mustWrite(t, filepath.Join(out, "v2", "index.json"), `{"presets":[
		{"name":"a","definition":"sqi/../../outside","sha256":"aa"},
		{"name":"b","definition":"sqi/../other","sha256":"bb"},
		{"name":"c","definition":"sqi/..\\..\\outside","sha256":"cc"}]}`)

	if err := presetgen.Publish(presetsDir, out, "sqi"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s was removed: %v", f, err)
		}
	}
}

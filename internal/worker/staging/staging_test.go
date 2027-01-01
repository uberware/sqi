// SPDX-License-Identifier: AGPL-3.0-or-later

package staging_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/worker/isolation"
	"github.com/uberware/sqi/internal/worker/protocol"
	"github.com/uberware/sqi/internal/worker/staging"
)

// testUID and testGID return a uid/gid a fake account can be given that this
// test can chown a scratch dir to without privilege: normally the current
// process's own uid/gid (a permitted no-op; see isolation.ChownRecursive), but
// a fixed non-zero synthetic pair when the current process is root, since
// isolation.CheckNotPrivileged refuses a uid-0 account whatever the caller's
// privilege (mirrors the same helper in internal/worker/session's tests).
func testUID() uint32 {
	if os.Getuid() == 0 {
		return 65534
	}
	return uint32(os.Getuid())
}

func testGID() uint32 {
	if os.Getuid() == 0 {
		return 65534
	}
	return uint32(os.Getgid())
}

// writeFile is a test helper that creates a file with content, failing the test
// on error.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// newTraversableTestRoot returns a directory rooted directly under /tmp,
// chmod'd 0711, for tests that need isolation's ancestor-traversability
// check to pass. t.TempDir() cannot be used: it is 0700, and on macOS $TMPDIR
// itself is 0700, so anything under it fails ValidateTraversable whatever the
// test does. Under /tmp only the directory MkdirTemp creates needs widening;
// every ancestor above it is traversable on every POSIX system. Mirrors
// internal/worker/isolation's newTraversableTestRoot test helper, which is
// unexported.
func newTraversableTestRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sqi-staging-traversable-*") //nolint:usetesting // t.TempDir() is 0700; see doc above
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o711); err != nil {
		t.Fatalf("chmod %q: %v", dir, err)
	}
	return dir
}

// fakeSync writes a shell script that records its args and copies src->dest with cp -R.
//
// Stager.runSync execs the configured command's first field directly, with no
// shell, so this works only where a "#!/bin/sh" script is directly
// executable, a POSIX kernel feature (binfmt_script) Windows lacks:
// exec.Command there runs only a native executable (.exe/.bat/.cmd), and this
// .sh file fails with "%1 is not a valid Win32 application". An
// operator-configured sync_command on a Windows worker has the same
// constraint. The skip lives here so every caller shares it.
func fakeSync(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fakeSync's fixture is a POSIX \"#!/bin/sh\" shebang script; Windows cannot " +
			"execute it directly (no binfmt_script equivalent: exec.Command needs a native " +
			".exe/.bat/.cmd), so this sync_command test fixture does not work there")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "sync.sh")
	body := "#!/bin/sh\ncp -R \"$1\" \"$2\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script + " {src} {dest}"
}

func TestStager_StageIn_CopiesAndMaps(t *testing.T) {
	// Arrange a source file.
	srcRoot := t.TempDir()
	srcFile := filepath.Join(srcRoot, "shot.ma")
	if err := os.WriteFile(srcFile, []byte("scene"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())

	rules, scratchDir, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
	}, nil, false)
	if err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if len(rules) != 1 || rules[0].SourcePath != srcFile {
		t.Fatalf("rules = %+v", rules)
	}
	if !strings.HasPrefix(rules[0].DestinationPath, scratchDir) {
		t.Fatalf("dest %q not under scratch %q", rules[0].DestinationPath, scratchDir)
	}
	if _, err := os.Stat(rules[0].DestinationPath); err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
}

// TestStager_StageIn_IsolatedFailsOnNonTraversableScratchBase covers staging's
// per-assignment guard: with a non-nil cred the attempt runs as another user,
// so StageIn validates the scratch base's ancestors (the check, and message,
// cmd/sqi-worker runs at boot only when isolation.required is set) and fails
// only this attempt rather than the worker.
func TestStager_StageIn_IsolatedFailsOnNonTraversableScratchBase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("isolation.ValidateTraversable is a no-op on Windows (see its doc): NTFS " +
			"access control is ACL-based, not permission-bit-based, so there is no ancestor " +
			"\"traversable bit\" for this test's 0700 ancestor to remove, and StageIn passes " +
			"the check this test expects to fail")
	}

	dir := t.TempDir()
	narrow := filepath.Join(dir, "narrow")
	if err := os.Mkdir(narrow, 0o700); err != nil {
		t.Fatalf("create narrow ancestor: %v", err)
	}
	scratchBase := filepath.Join(narrow, "scratch")

	provider := isolation.NewFake(map[string]isolation.FakeAccount{"render": {UID: testUID(), GID: testGID()}})
	cred, err := provider.Resolve(context.Background(), isolation.Spec{User: "render"})
	if err != nil {
		t.Fatalf("resolve credential: %v", err)
	}

	s := staging.New(scratchBase, fakeSync(t), false, discard())
	_, _, err = s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: "/nope", Direction: "IN"},
	}, cred, false)

	if err == nil {
		t.Fatal("expected an error naming the non-traversable ancestor; got nil")
	}
	if !strings.Contains(err.Error(), narrow) {
		t.Errorf("err = %v, want it to name the offending ancestor %q", err, narrow)
	}
}

// TestStager_StageIn_NonIsolatedSkipsAncestorValidation proves the
// per-assignment check applies to isolated attempts only: the narrow ancestor
// that fails an isolated StageIn above must not stop a nil-credential one,
// since no other identity needs to chdir through it.
func TestStager_StageIn_NonIsolatedSkipsAncestorValidation(t *testing.T) {
	dir := t.TempDir()
	narrow := filepath.Join(dir, "narrow")
	if err := os.Mkdir(narrow, 0o700); err != nil {
		t.Fatalf("create narrow ancestor: %v", err)
	}
	scratchBase := filepath.Join(narrow, "scratch")

	srcRoot := t.TempDir()
	srcFile := filepath.Join(srcRoot, "shot.ma")
	writeFile(t, srcFile, "scene")

	s := staging.New(scratchBase, fakeSync(t), false, discard())
	_, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
	}, nil, false)
	if err != nil {
		t.Fatalf("StageIn (nil credential) under a narrow-but-self-owned ancestor: %v", err)
	}
}

func TestStager_StageIn_FailsWhenSyncFails(t *testing.T) {
	scratch := t.TempDir()
	s := staging.New(scratch, "false {src} {dest}", false, discard()) // `false` exits non-zero
	_, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: "/nope", Direction: "IN"},
	}, nil, false)
	if err == nil {
		t.Fatal("want error from failing sync command")
	}
}

func TestStager_StageOut_CopiesBack(t *testing.T) {
	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())
	// Create a staged scratch dir with an output file at the index-namespaced
	// path. StageOut looks for OUT entries at <scratchDir>/<index>/<basename>;
	// the single OUT entry is at slice index 0, so the staged file lives under
	// "0/render.exr".
	scratchDir := filepath.Join(scratch, "job1", "att1")
	stagedDir := filepath.Join(scratchDir, "0")
	if err := os.MkdirAll(stagedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The output's original path (dest of copy-back) is a fresh temp file path.
	outOrig := filepath.Join(t.TempDir(), "render.exr")
	writeFile(t, filepath.Join(stagedDir, "render.exr"), "pixels")

	err := s.StageOut(context.Background(), scratchDir, []protocol.StageEntry{
		{Path: outOrig, Direction: "OUT", ObjectType: "FILE"},
	})
	if err != nil {
		t.Fatalf("StageOut: %v", err)
	}
	if _, err := os.Stat(outOrig); err != nil {
		t.Fatalf("output not copied back: %v", err)
	}
}

// TestStager_StageIn_RulesHaveFormat verifies that StageIn populates
// SourcePathFormat on every path-map rule it returns. An empty format violates
// the OpenJD pathmapping-1.0 schema ("POSIX"|"WINDOWS" required).
func TestStager_StageIn_RulesHaveFormat(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "shot.ma")
	writeFile(t, srcFile, "scene")

	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())

	rules, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
	}, nil, false)
	if err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	for i, r := range rules {
		if r.SourcePathFormat == "" {
			t.Errorf("rules[%d].SourcePathFormat is empty; want POSIX or WINDOWS", i)
		}
	}
}

// TestStager_StageIn_URISourceFormat verifies that a staged URI source is
// labeled "URI" for a job that declares EXPR and "POSIX" for one that does not,
// matching the server's labels for the same source. The entries are OUT, so
// nothing is copied from the URI.
func TestStager_StageIn_URISourceFormat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exprJob bool
		want    string
	}{
		{"EXPR job", true, "URI"},
		{"base job", false, "POSIX"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := staging.New(t.TempDir(), fakeSync(t), false, discard())

			rules, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
				{Path: "s3://bucket/renders/out.exr", Direction: "OUT", ObjectType: "FILE"},
			}, nil, tc.exprJob)
			if err != nil {
				t.Fatalf("StageIn: %v", err)
			}
			if len(rules) != 1 || rules[0].SourcePathFormat != tc.want {
				t.Errorf("rules = %+v; want one rule with SourcePathFormat %q", rules, tc.want)
			}
		})
	}
}

// TestStager_StageIn_NoBasenameCollision verifies that two IN entries with the
// same basename (e.g. /showA/scene.ma and /showB/scene.ma) are staged to
// distinct per-index paths and that both path-map rules reference the correct
// staged files.
func TestStager_StageIn_NoBasenameCollision(t *testing.T) {
	src1Dir := t.TempDir()
	src2Dir := t.TempDir()
	src1 := filepath.Join(src1Dir, "scene.ma")
	src2 := filepath.Join(src2Dir, "scene.ma")
	writeFile(t, src1, "scene-A")
	writeFile(t, src2, "scene-B")

	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())

	rules, scratchDir, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
		{Path: src1, Direction: "IN", ObjectType: "FILE"},
		{Path: src2, Direction: "IN", ObjectType: "FILE"},
	}, nil, false)
	if err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("want 2 rules; got %d", len(rules))
	}

	// Destinations must be distinct (no collision).
	if rules[0].DestinationPath == rules[1].DestinationPath {
		t.Errorf("both entries staged to the same path: %q", rules[0].DestinationPath)
	}

	// Both staged files must exist under the scratch dir.
	for i, r := range rules {
		if !strings.HasPrefix(r.DestinationPath, scratchDir) {
			t.Errorf("rules[%d].DestinationPath %q not under scratchDir %q", i, r.DestinationPath, scratchDir)
		}
		if _, err := os.Stat(r.DestinationPath); err != nil {
			t.Errorf("rules[%d] staged file %q missing: %v", i, r.DestinationPath, err)
		}
	}

	// Source paths must map back to their originals.
	if rules[0].SourcePath != src1 {
		t.Errorf("rules[0].SourcePath = %q; want %q", rules[0].SourcePath, src1)
	}
	if rules[1].SourcePath != src2 {
		t.Errorf("rules[1].SourcePath = %q; want %q", rules[1].SourcePath, src2)
	}
}

// TestStager_StageOut_ConsistentWithStageIn verifies that StageOut reads back
// from the same per-index subdirectories that StageIn wrote, even when multiple
// INOUT entries share the same basename, so a task's modified outputs
// are copied back to the correct originals.
func TestStager_StageOut_ConsistentWithStageIn(t *testing.T) {
	src1Dir := t.TempDir()
	src2Dir := t.TempDir()
	src1 := filepath.Join(src1Dir, "output.exr")
	src2 := filepath.Join(src2Dir, "output.exr")
	writeFile(t, src1, "data-A")
	writeFile(t, src2, "data-B")

	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())

	entries := []protocol.StageEntry{
		{Path: src1, Direction: "INOUT", ObjectType: "FILE"},
		{Path: src2, Direction: "INOUT", ObjectType: "FILE"},
	}

	_, scratchDir, err := s.StageIn(context.Background(), "job1", "att1", entries, nil, false)
	if err != nil {
		t.Fatalf("StageIn: %v", err)
	}

	// Simulate worker output: overwrite the staged files.
	writeFile(t, filepath.Join(scratchDir, "0", "output.exr"), "result-A")
	writeFile(t, filepath.Join(scratchDir, "1", "output.exr"), "result-B")

	if err := s.StageOut(context.Background(), scratchDir, entries); err != nil {
		t.Fatalf("StageOut: %v", err)
	}

	// Each original must receive the correct result from its per-index staging path.
	got1, err := os.ReadFile(src1)
	if err != nil {
		t.Fatalf("read src1: %v", err)
	}
	got2, err := os.ReadFile(src2)
	if err != nil {
		t.Fatalf("read src2: %v", err)
	}
	if string(got1) != "result-A" {
		t.Errorf("src1 = %q; want %q", got1, "result-A")
	}
	if string(got2) != "result-B" {
		t.Errorf("src2 = %q; want %q", got2, "result-B")
	}
}

// TestStager_StageIn_MapsOutputEntries verifies that OUT entries get a scratch
// destination and a path-map rule (so swap_in_place/flags/env redirect the task's
// output into scratch), and that the per-index scratch subdirectory is created so
// the task can write there, without copying any bytes in (an output has nothing
// to copy in, and its original path may not exist yet). Without the rule the
// task writes to the real path and copy-out fails on a missing scratch file.
func TestStager_StageIn_MapsOutputEntries(t *testing.T) {
	inDir := t.TempDir()
	inFile := filepath.Join(inDir, "in.txt")
	writeFile(t, inFile, "input")
	// A not-yet-existing output directory: if StageIn tried to copy it in, the
	// fake `cp -R` would fail and StageIn would return an error.
	outOrig := filepath.Join(t.TempDir(), "renders")

	scratch := t.TempDir()
	s := staging.New(scratch, fakeSync(t), false, discard())

	entries := []protocol.StageEntry{
		{Path: inFile, Direction: "IN", ObjectType: "FILE"},
		{Path: outOrig, Direction: "OUT", ObjectType: "DIRECTORY"},
	}
	rules, scratchDir, err := s.StageIn(context.Background(), "job1", "att1", entries, nil, false)
	if err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("want 2 rules (IN + OUT); got %d: %+v", len(rules), rules)
	}

	var outRule *protocol.PathMapRule
	for i := range rules {
		if rules[i].SourcePath == outOrig {
			outRule = &rules[i]
		}
	}
	if outRule == nil {
		t.Fatalf("no path-map rule for the OUT entry %q; rules=%+v", outOrig, rules)
	}
	wantDest := filepath.Join(scratchDir, "1", "renders")
	if outRule.DestinationPath != wantDest {
		t.Errorf("OUT dest = %q; want %q", outRule.DestinationPath, wantDest)
	}
	// The per-index scratch subdir must exist so the task can write its output.
	if _, err := os.Stat(filepath.Join(scratchDir, "1")); err != nil {
		t.Errorf("scratch subdir for OUT entry not created: %v", err)
	}
}

func TestStager_Configured(t *testing.T) {
	if staging.New("", "", false, discard()).Configured() {
		t.Error("empty config should not be Configured")
	}
	if !staging.New("/s", "rsync {src} {dest}", false, discard()).Configured() {
		t.Error("full config should be Configured")
	}
}

// TestStager_StageIn_AncestorModeDecidedPerWorker proves the scratch base and
// job directory's mode is a per-worker setting made once at construction
// ([staging.WithIsolationCapable]), not one keyed on a call's cred: a worker
// capable of isolation creates them 0711 whichever kind of attempt reaches a
// fresh scratch base first (a non-isolated attempt creating it at 0750 would
// fail every isolated attempt after it). A worker not marked capable keeps
// 0750 even if an assignment carries a credential: it cannot isolate, so it
// gets no directory traversable by everyone.
func TestStager_StageIn_AncestorModeDecidedPerWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}

	assertMode := func(t *testing.T, path string, want os.FileMode) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %q: %v", path, err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode = %04o, want %04o", path, got, want)
		}
	}

	newCred := func(t *testing.T) *isolation.Credential {
		t.Helper()
		provider := isolation.NewFake(map[string]isolation.FakeAccount{"render": {UID: testUID(), GID: testGID()}})
		cred, err := provider.Resolve(context.Background(), isolation.Spec{User: "render"})
		if err != nil {
			t.Fatalf("resolve credential: %v", err)
		}
		return cred
	}

	t.Run("capable worker: non-isolated assignment first still gets 0711", func(t *testing.T) {
		scratch := t.TempDir()
		base := filepath.Join(scratch, "base")
		s := staging.New(base, fakeSync(t), false, discard(), staging.WithIsolationCapable(true))

		srcFile := filepath.Join(t.TempDir(), "in.txt")
		writeFile(t, srcFile, "x")

		// A non-isolated (cred == nil) attempt reaches the fresh base first.
		if _, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
			{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
		}, nil, false); err != nil {
			t.Fatalf("StageIn (nil credential): %v", err)
		}
		assertMode(t, base, 0o711)
		assertMode(t, filepath.Join(base, "job1"), 0o711)
	})

	t.Run("capable worker: isolated assignment first also gets 0711", func(t *testing.T) {
		scratch := newTraversableTestRoot(t)
		base := filepath.Join(scratch, "base")
		s := staging.New(base, fakeSync(t), false, discard(), staging.WithIsolationCapable(true))

		srcFile := filepath.Join(t.TempDir(), "in.txt")
		writeFile(t, srcFile, "x")

		if _, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
			{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
		}, newCred(t), false); err != nil {
			t.Fatalf("StageIn (isolated): %v", err)
		}
		assertMode(t, base, 0o711)
		assertMode(t, filepath.Join(base, "job1"), 0o711)
	})

	t.Run("non-capable worker stays 0750 even for an isolated assignment", func(t *testing.T) {
		scratch := newTraversableTestRoot(t)
		base := filepath.Join(scratch, "base")
		// No WithIsolationCapable: zero-value / non-capable, matching a
		// worker that can never assume another identity.
		s := staging.New(base, fakeSync(t), false, discard())

		srcFile := filepath.Join(t.TempDir(), "in.txt")
		writeFile(t, srcFile, "x")

		if _, _, err := s.StageIn(context.Background(), "job1", "att1", []protocol.StageEntry{
			{Path: srcFile, Direction: "IN", ObjectType: "FILE"},
		}, newCred(t), false); err != nil {
			t.Fatalf("StageIn (isolated, non-capable worker): %v", err)
		}
		assertMode(t, base, 0o750)
		assertMode(t, filepath.Join(base, "job1"), 0o750)
	})
}

// TestStager_OnePathInSeveralParameters stages one path declared as both an
// input and an output. Every PATH parameter holding it is mapped to one scratch
// copy, so the output is copied back from where the task wrote it.
func TestStager_OnePathInSeveralParameters(t *testing.T) {
	for _, tc := range []struct{ name, first, second, suffix string }{
		{"input first", "IN", "OUT", ""},
		{"output first", "OUT", "IN", ""},
		{"trailing separator", "IN", "OUT", "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "scene.txt")
			writeFile(t, src, "in")
			s := staging.New(t.TempDir(), "", true, discard())
			entries := []protocol.StageEntry{
				{Path: src, Direction: tc.first, ObjectType: "FILE"},
				{Path: src + tc.suffix, Direction: tc.second, ObjectType: "FILE"},
			}
			rules, scratch, err := s.StageIn(t.Context(), "job", "attempt", entries, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rules {
				if r.DestinationPath != rules[0].DestinationPath {
					t.Fatalf("rules = %+v, want one scratch copy for the one path", rules)
				}
			}
			got, err := os.ReadFile(rules[0].DestinationPath)
			if err != nil || string(got) != "in" {
				t.Fatalf("staged input = %q, %v; want %q", got, err, "in")
			}
			writeFile(t, rules[0].DestinationPath, "out")
			if err := s.StageOut(t.Context(), scratch, entries); err != nil {
				t.Fatalf("StageOut: %v", err)
			}
			if got, err := os.ReadFile(src); err != nil || string(got) != "out" {
				t.Errorf("output = %q, %v; want %q", got, err, "out")
			}
		})
	}
}

// TestStager_URIFolderWithATrailingSlash stages a URI folder named with and
// without a trailing slash to one scratch copy, and maps what is below it.
func TestStager_URIFolderWithATrailingSlash(t *testing.T) {
	for _, exprJob := range []bool{true, false} {
		s := staging.New(t.TempDir(), "", true, discard())
		rules, _, err := s.StageIn(t.Context(), "job", "attempt", []protocol.StageEntry{
			{Path: "s3://b/d/", Direction: "OUT"}, {Path: "s3://b/d", Direction: "OUT"},
		}, nil, exprJob)
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != 1 {
			t.Fatalf("exprJob %v: rules = %+v, want one", exprJob, rules)
		}
		want := filepath.Join(rules[0].DestinationPath, "x.exr")
		if got, _ := expr.MapPath("s3://b/d/x.exr", []expr.PathMapRule{rules[0].Expr()}, expr.PathNative); got != want {
			t.Errorf("exprJob %v: a path below the folder maps to %q, want %q", exprJob, got, want)
		}
	}
}

// TestStager_OnePathSpelledTwoWays maps each spelling of a path to the one
// scratch copy, whichever comes first.
func TestStager_OnePathSpelledTwoWays(t *testing.T) {
	for _, pair := range [][2]string{
		{`//srv/share/x`, `\\srv\share\x`},
		{`\\srv\share\x`, `//srv/share/x`},
		{"s3://b/x", "S3://B/x"},
	} {
		s := staging.New(t.TempDir(), "", true, discard())
		rules, _, err := s.StageIn(t.Context(), "job", "attempt", []protocol.StageEntry{
			{Path: pair[0], Direction: "OUT"}, {Path: pair[1], Direction: "OUT"},
		}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != 2 || rules[0].SourcePath != pair[0] || rules[1].SourcePath != pair[1] ||
			rules[0].DestinationPath != rules[1].DestinationPath {
			t.Errorf("%q: rules = %+v, want one per spelling with the same destination", pair, rules)
		}
	}
}

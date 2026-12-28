// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestExecutor_StagedStorageRoot stages a folder that is itself a storage
// location's root, registered with a trailing slash. The task gets the scratch
// copy, not the location's path on this worker.
func TestExecutor_StagedStorageRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs a POSIX shell command")
	}
	root, other := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("staged"), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	exec, nc, dir := newTestExecutorConfig(t, executor.Config{StagingScratchDir: scratch, StagingDefaults: true})
	out := filepath.Join(dir, "out.txt")
	msg := makeAssign("exit", nil)
	msg.OnRun = &protocol.Action{Command: "/bin/sh", Args: []string{"-c", `printf %s "$1" > "$2"`, "sh", "{{Param.Dir}}", out}}
	msg.JobParameters = map[string]string{"Dir": root}
	msg.JobParameterTypes = map[string]string{"Dir": "PATH"}
	msg.PathDeliveries = []protocol.PathDelivery{{Kind: "swap_in_place"}, {Kind: "stage_locally"}, {Kind: "translation_file"}}
	msg.Staging = []protocol.StageEntry{{Path: root, Direction: "IN", ObjectType: "DIRECTORY"}}
	msg.PathMap = []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: root + "/", DestinationPath: other}}
	if err := exec.Dispatch(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, nc, 2, 10*time.Second)
	if last := nc.lastStatus(); last.Status != "succeeded" {
		t.Fatalf("status = %q: %s", last.Status, last.Message)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), scratch) {
		t.Errorf("Param.Dir = %q, want a path in the scratch directory %q", got, scratch)
	}
}

// TestExecutor_StagedObjectKeepsItsBucketsRule stages one object of a bucket.
// The storage location's rule still maps the bucket's other objects.
func TestExecutor_StagedObjectKeepsItsBucketsRule(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs a POSIX shell command")
	}
	sync := filepath.Join(t.TempDir(), "sync.sh")
	if err := os.WriteFile(sync, []byte("#!/bin/sh\necho staged > \"$2\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	exec, nc, dir := newTestExecutorConfig(t, executor.Config{StagingScratchDir: scratch, StagingSyncCommand: sync + " {src} {dest}"})
	out := filepath.Join(dir, "out.txt")
	msg := makeAssign("exit", nil)
	msg.OnRun = &protocol.Action{Command: "/bin/sh", Args: []string{"-c", `printf %s "$1" > "$2"`, "sh", "{{Param.Tex}}", out}}
	msg.JobParameters = map[string]string{"Scene": "s3://b/scene.ma", "Tex": "s3://b/tex.png"}
	msg.JobParameterTypes = map[string]string{"Scene": "PATH", "Tex": "PATH"}
	msg.PathDeliveries = []protocol.PathDelivery{{Kind: "swap_in_place"}, {Kind: "stage_locally"}}
	msg.Staging = []protocol.StageEntry{{Path: "s3://b/scene.ma", Direction: "IN", ObjectType: "FILE"}}
	msg.PathMap = []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: "s3://b/", DestinationPath: "/mnt/b"}}
	if err := exec.Dispatch(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, nc, 2, 10*time.Second)
	if last := nc.lastStatus(); last.Status != "succeeded" {
		t.Fatalf("status = %q: %s", last.Status, last.Message)
	}
	if got, err := os.ReadFile(out); err != nil || string(got) != "/mnt/b/tex.png" {
		t.Errorf("Param.Tex = %q, %v; want /mnt/b/tex.png", got, err)
	}
}

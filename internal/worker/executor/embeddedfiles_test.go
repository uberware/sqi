// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// runEmbedded runs msg, whose scripts append to the returned file, and returns
// the lines written once the last environment has exited.
func runEmbedded(t *testing.T, msg *protocol.AssignMsg, out string, lines int) []string {
	t.Helper()
	e, rec := faultTestExecutor(t, Config{}, DiscardOutput{})
	if err := e.Dispatch(context.Background(), msg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if m := waitTerminal(t, rec); m.Status != "succeeded" {
		t.Fatalf("terminal = %q (%q), want succeeded", m.Status, m.Message)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(out)
		if got := strings.Fields(string(data)); err == nil && len(got) >= lines {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("scripts wrote %q within 10s, want %d lines", data, lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func shFile(ref string) *protocol.Action {
	return &protocol.Action{Command: "sh", Args: []string{"{{" + ref + "}}"}}
}

// Every action runs its own script's file, whatever the other scripts of the
// job call theirs: Template Schemas §6 has a script's files written before each
// of its actions, and §6.1 gives a file with no filename one of its own.
func TestExecutor_EmbeddedFilesOfOneNameStayApart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	for name, filename := range map[string]string{"no filename": "", "one filename": "run.sh"} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "out.txt")
			file := func(label string) []protocol.EmbeddedFile {
				return []protocol.EmbeddedFile{{Name: "run", Filename: filename, Data: "echo " + label + " >> " + out}}
			}
			msg := faultAssign(shFile("Task.File.run"))
			msg.EmbeddedFiles = file("task")
			for _, env := range []string{"A", "B"} {
				msg.Environments = append(msg.Environments, protocol.AssignEnvironment{
					Name: env, EmbeddedFiles: file(env), OnEnter: shFile("Env.File.run"), OnExit: shFile("Env.File.run"),
				})
			}
			got := runEmbedded(t, msg, out, 5)
			if want := []string{"A", "B", "task", "B", "A"}; !slices.Equal(got, want) {
				t.Errorf("scripts ran %v, want %v", got, want)
			}
		})
	}
}

// An environment variable may hold the path of the environment's file, so the
// step's file must not replace it.
func TestExecutor_TaskReadsTheEnvironmentsOwnFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	msg := faultAssign(&protocol.Action{Command: "sh", Args: []string{"-c", `sh "$SETUP"`}})
	msg.EmbeddedFiles = []protocol.EmbeddedFile{{Name: "run", Data: "echo task >> " + out}}
	msg.Environments = []protocol.AssignEnvironment{{
		Name:          "env",
		Variables:     map[string]string{"SETUP": "{{Env.File.run}}"},
		EmbeddedFiles: []protocol.EmbeddedFile{{Name: "run", Data: "echo env >> " + out}},
	}}
	if got := runEmbedded(t, msg, out, 1); !slices.Equal(got, []string{"env"}) {
		t.Errorf("ran %v, want the environment's file", got)
	}
}

// FEATURE_BUNDLE_1 allows a 512-character name, longer than a file name may be.
func TestExecutor_LongEmbeddedFileName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell commands")
	}
	out := filepath.Join(t.TempDir(), "out.txt")
	name := strings.Repeat("n", 512)
	msg := faultAssign(shFile("Task.File." + name))
	msg.EmbeddedFiles = []protocol.EmbeddedFile{{Name: name, Data: "echo ok >> " + out}}
	if got := runEmbedded(t, msg, out, 1); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("ran %v", got)
	}
}

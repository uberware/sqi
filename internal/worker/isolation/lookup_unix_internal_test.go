// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package isolation

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The probe itself, run as the test's own account: what each kind of candidate
// reads as, and that a name with shell syntax in it is only ever a name.
func TestLookup_Probe(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may execute any file with an execute bit")
	}
	dir := t.TempDir()
	write := func(name string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plain, other := write("plain", 0o600), write("other", 0o600)
	tool := write("tool", 0o700)
	odd := write("$(touch pwned) `x` \"q\" 'r'\nfound 0", 0o700)
	absent, folder := filepath.Join(dir, "absent"), filepath.Join(dir, "folder")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		candidates []string
		want       string
		denied     []string
	}{
		{"first of two", []string{tool, odd}, tool, nil},
		{"after what cannot run", []string{absent, folder, plain, tool, other}, tool, []string{plain}},
		{"none", []string{absent, plain, folder, other}, "", []string{plain, other}},
		{"shell syntax", []string{absent, odd}, odd, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			got, denied, err := runLookup(ctx, lookupCommand(ctx, tc.candidates), tc.candidates)
			if err != nil || got != tc.want || !slices.Equal(denied, tc.denied) {
				t.Errorf("= %q, %q, %v; want %q, %q", got, denied, err, tc.want, tc.denied)
			}
		})
	}
}

// Nothing of the worker's environment reaches the probe.
func TestLookup_ProbeEnvironment(t *testing.T) {
	t.Setenv("ENV", "/job/startup")
	cmd := lookupCommand(context.Background(), []string{"/x"})
	if want := []string{"PATH=/usr/bin:/bin"}; !slices.Equal(cmd.Env, want) {
		t.Errorf("Env = %q; want %q", cmd.Env, want)
	}
}

func TestLookup_ProbeThatFailsIsAnError(t *testing.T) {
	ctx := context.Background()
	for name, script := range map[string]string{
		"exit status": "echo found 0; exit 3",
		"no number":   "echo found",
		"bad index":   "echo found 7",
		"bad verdict": "echo maybe 0",
	} {
		t.Run(name, func(t *testing.T) {
			cmd := lookupCommand(ctx, []string{"/x"})
			cmd.Args[2] = script
			if path, _, err := runLookup(ctx, cmd, []string{"/x"}); err == nil {
				t.Errorf("= %q; want an error", path)
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, _, err := runLookup(ctx, lookupCommand(ctx, []string{"/x"}), []string{"/x"}); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v; want the cancel", err)
		}
	})
}

// However the probe misbehaves, the caller gets an error soon, and never an
// answer that reads as "nothing found".
func TestLookup_ProbeWaitIsBounded(t *testing.T) {
	const bound = 4 * time.Second
	for _, tc := range []struct {
		name    string
		script  string
		timeout time.Duration
		// unkillable stands for a probe stuck in the kernel, which a kill does
		// not end.
		unkillable bool
		want       error
	}{
		{name: "child holds the output", script: "sleep 8 & exit 0", timeout: time.Minute, want: exec.ErrWaitDelay},
		{name: "child holds the output past the timeout", script: "sleep 8 & exit 0", timeout: 200 * time.Millisecond, want: context.DeadlineExceeded},
		{name: "does not end", script: "exec sleep 8", timeout: 200 * time.Millisecond, unkillable: true, want: context.DeadlineExceeded},
		{name: "prints too much", script: `i=0; while [ $i -lt 1000 ]; do echo "denied 0"; i=$((i+1)); done; exit 0`, timeout: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			cmd := lookupCommand(ctx, []string{"/x"})
			cmd.Args[2] = tc.script
			if tc.unkillable {
				cmd.Cancel = func() error { return nil }
			}
			start := time.Now()
			path, denied, err := runLookup(ctx, cmd, []string{"/x"})
			if took := time.Since(start); took > bound {
				t.Errorf("returned after %v; want within %v", took, bound)
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("= %q, %d denied, %v; want error %v", path, len(denied), err, tc.want)
			}
		})
	}
}

// An answer that arrives once the context has ended is not used.
func TestLookup_LateAnswerIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, script := range []string{"exit 0", "echo found 0"} {
		// The probe does not know of the cancel, so it ends well.
		cmd := lookupCommand(context.Background(), []string{"/x"})
		cmd.Args[2] = script
		if path, _, err := runLookup(ctx, cmd, []string{"/x"}); !errors.Is(err, context.Canceled) {
			t.Errorf("%q: = %q, %v; want the cancel", script, path, err)
		}
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package isolation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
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

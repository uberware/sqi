// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package brokerauth_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/brokerauth"
)

// TestRestrictHint_CommandMakesTheSeedLoadable types the commands from the hint
// into each shell an operator may use. The seed's directory grants
// BUILTIN\Users (S-1-5-32-545) read access, which the seed inherits, and its
// name holds a space, which the command has to quote.
func TestRestrictHint_CommandMakesTheSeedLoadable(t *testing.T) {
	shells := []struct {
		name string
		argv []string
	}{
		{"cmd", []string{"cmd", "/q"}},
		{"powershell", []string{"powershell", "-NoProfile", "-NonInteractive", "-Command", "-"}},
	}
	for _, tt := range shells {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "worker data")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), "icacls", dir, "/grant", "*S-1-5-32-545:(OI)(CI)R").CombinedOutput(); err != nil {
				t.Fatalf("icacls %s: %v: %s", dir, err, out)
			}
			path := filepath.Join(dir, "worker.nk")
			seed, _, err := brokerauth.GenerateSeed()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, seed, 0o600); err != nil {
				t.Fatal(err)
			}
			// An entry of the file's own, which removing inheritance leaves:
			// NETWORK SERVICE (S-1-5-20).
			if out, err := exec.CommandContext(t.Context(), "icacls", path, "/grant", "*S-1-5-20:R").CombinedOutput(); err != nil {
				t.Fatalf("icacls %s: %v: %s", path, err, out)
			}
			if _, err := brokerauth.LoadSeed(path); err == nil {
				t.Fatal("LoadSeed accepted a seed BUILTIN\\Users can read; the fixture is wrong")
			}

			_, command, found := strings.Cut(brokerauth.RestrictHint(path), ": ")
			if !found {
				t.Fatalf("no command in the hint %q", brokerauth.RestrictHint(path))
			}
			cmd := exec.CommandContext(t.Context(), tt.argv[0], tt.argv[1:]...)
			cmd.Stdin = strings.NewReader(strings.ReplaceAll(command, ", and then: ", "\r\n") + "\r\n")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Logf("%s: %v", tt.name, err)
			}
			if _, err := brokerauth.LoadSeed(path); err != nil {
				t.Errorf("LoadSeed after running %q: %v\n%s", command, err, out)
			}
		})
	}
}

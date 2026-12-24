// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package fsutil_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/uberware/sqi/internal/fsutil"
)

// ownedByAdministrators makes BUILTIN\Administrators the owner of path, as
// Windows does for every file an elevated administrator creates. Only such a
// session may set that owner, so the test is skipped in any other.
func ownedByAdministrators(t *testing.T, path string) {
	t.Helper()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION, admins, nil, nil, nil)
	if errors.Is(err, windows.ERROR_INVALID_OWNER) || errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Skipf("needs an elevated administrator session: %v", err)
	}
	if err != nil {
		t.Fatalf("set owner of %s: %v", path, err)
	}
}

func requireRestricted(t *testing.T, path string, want bool) {
	t.Helper()
	got, err := fsutil.IsRestricted(path)
	if err != nil {
		t.Fatalf("IsRestricted: %v", err)
	}
	if got != want {
		t.Errorf("IsRestricted = %v, want %v", got, want)
	}
}

// icacls runs icacls on path with args.
func icacls(t *testing.T, path string, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), "icacls", append([]string{path}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("icacls %s %v: %v: %s", path, args, err, out)
	}
}

// TestIsRestricted_AcceptsTheReadingUser covers a file whose owner is
// BUILTIN\Administrators and which grants the account reading it: the key
// file an elevated administrator writes, and one an operator restricts with
// icacls.
func TestIsRestricted_AcceptsTheReadingUser(t *testing.T) {
	t.Run("written by WriteSecret", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "worker.nk")
		if err := fsutil.WriteSecret(path, []byte("SEED")); err != nil {
			t.Fatal(err)
		}
		ownedByAdministrators(t, path)
		requireRestricted(t, path, true)
	})
	t.Run("restricted with icacls", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "worker.nk")
		if err := os.WriteFile(path, []byte("SEED"), 0o600); err != nil {
			t.Fatal(err)
		}
		ownedByAdministrators(t, path)
		icacls(t, path, "/inheritance:r", "/grant:r", os.Getenv("USERNAME")+":F")
		requireRestricted(t, path, true)
	})
}

// TestIsRestricted_RejectsAnotherAccount pins that a protected file granting
// any account other than its owner, the reader and the administrative
// principals is still refused. S-1-5-32-545 is BUILTIN\Users.
func TestIsRestricted_RejectsAnotherAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.nk")
	if err := fsutil.WriteSecret(path, []byte("SEED")); err != nil {
		t.Fatal(err)
	}
	icacls(t, path, "/grant", "*S-1-5-32-545:R")
	requireRestricted(t, path, false)
}

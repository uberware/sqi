// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package fsutil_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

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

// TestIsRestricted_AcceptsTheReadingUser covers files whose owner is
// BUILTIN\Administrators: the key file an elevated administrator writes, and
// one an operator restricts to the account reading it with icacls.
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

// grants reports whether path's DACL has an entry for sid.
func grants(t *testing.T, path string, sid *windows.SID) bool {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("security of %s: %v", path, err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("DACL of %s: %v", path, err)
	}
	for i := range uint32(acl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if sid.Equals((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return true
		}
	}
	return false
}

// currentUser is the account the test runs as.
func currentUser(t *testing.T) *windows.SID {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return user.User.Sid
}

// TestWriteSecret_GrantsTheWriterOnlyWithoutAdministrators covers a key an
// elevated administrator writes for a service under another account to read:
// a grant to that administrator would make the service refuse the file.
// A writer without Administrators needs its own grant to read the key back.
func TestWriteSecret_GrantsTheWriterOnlyWithoutAdministrators(t *testing.T) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	elevated, err := windows.Token(0).IsMember(admins)
	if err != nil {
		t.Fatal(err)
	}
	user := currentUser(t)
	if user.IsWellKnown(windows.WinLocalSystemSid) {
		t.Skip("LocalSystem is always granted")
	}

	path := filepath.Join(t.TempDir(), "worker.nk")
	// Replacing a file that does grant the writer must drop the grant too.
	if err := os.WriteFile(path, []byte("OLD"), 0o600); err != nil {
		t.Fatal(err)
	}
	icacls(t, path, "/grant", "*"+user.String()+":F")
	if err := fsutil.WriteSecret(path, []byte("SEED")); err != nil {
		t.Fatal(err)
	}

	if got := grants(t, path, user); got == elevated {
		t.Errorf("grant to the writer = %v with Administrators = %v", got, elevated)
	}
	if !grants(t, path, admins) {
		t.Error("no grant to Administrators")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "SEED" {
		t.Errorf("writer read back %q, %v", got, err)
	}
	requireRestricted(t, path, true)
}

// TestCreateSecretExclusive_GrantsTheWriter covers a database or backup file,
// which the account that wrote it may later open without elevation.
func TestCreateSecretExclusive_GrantsTheWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sqi.db")
	if err := fsutil.CreateSecretExclusive(path); err != nil {
		t.Fatal(err)
	}
	if !grants(t, path, currentUser(t)) {
		t.Error("no grant to the writer")
	}
}

// setProtectedDACL replaces path's DACL with the one in sddl.
func setProtectedDACL(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SDDL %q: %v", sddl, err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil)
	if err != nil {
		t.Fatalf("set DACL of %s: %v", path, err)
	}
}

// TestIsRestricted_ConditionalEntries covers the entry types icacls cannot
// write. A conditional allow entry (XA) grants access when its condition
// holds, so it counts as a grant; a conditional deny (XD) never widens access.
// BU is BUILTIN\Users, SY LocalSystem and BA BUILTIN\Administrators.
func TestIsRestricted_ConditionalEntries(t *testing.T) {
	const condition = "(Member_of {SID(BA)})"
	tests := []struct {
		name string
		ace  string
		want bool
	}{
		{"allow for another account", "(XA;;FR;;;BU;" + condition + ")", false},
		{"allow for a sanctioned account", "(XA;;FR;;;BA;" + condition + ")", true},
		{"deny for another account", "(XD;;FR;;;BU;" + condition + ")", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "worker.nk")
			if err := os.WriteFile(path, []byte("SEED"), 0o600); err != nil {
				t.Fatal(err)
			}
			setProtectedDACL(t, path, "D:P"+tc.ace+"(A;;FA;;;SY)(A;;FA;;;BA)")
			requireRestricted(t, path, tc.want)
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package fsutil

import (
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// disableAdministrators runs the rest of the test on a thread whose token holds
// BUILTIN\Administrators for denial only, as a process started without
// elevation does.
func disableAdministrators(t *testing.T) {
	t.Helper()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	var process windows.Token
	err = windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_IMPERSONATE, &process)
	if err != nil {
		t.Fatalf("open process token: %v", err)
	}
	defer process.Close()

	create := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")
	disabled := []windows.SIDAndAttributes{{Sid: admins}}
	var restricted windows.Token
	ok, _, err := create.Call(uintptr(process), 0,
		uintptr(len(disabled)), uintptr(unsafe.Pointer(&disabled[0])),
		0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	if ok == 0 {
		t.Fatalf("CreateRestrictedToken: %v", err)
	}
	defer restricted.Close()

	var impersonation windows.Token
	err = windows.DuplicateTokenEx(restricted, windows.MAXIMUM_ALLOWED, nil,
		windows.SecurityImpersonation, windows.TokenImpersonation, &impersonation)
	if err != nil {
		t.Fatalf("DuplicateTokenEx: %v", err)
	}
	defer impersonation.Close()

	runtime.LockOSThread()
	if err := windows.SetThreadToken(nil, impersonation); err != nil {
		runtime.UnlockOSThread()
		t.Fatalf("SetThreadToken: %v", err)
	}
	t.Cleanup(func() {
		// The thread stays locked, and so dies with the test, if it cannot
		// drop the token.
		if err := windows.RevertToSelf(); err != nil {
			t.Errorf("RevertToSelf: %v", err)
			return
		}
		runtime.UnlockOSThread()
	})
}

// TestKeyNeedsWriterGrant_WithoutAdministrators covers the writer that must
// keep its own access, which a test run from an elevated session does not
// otherwise reach: a non-administrator reading back the key it wrote.
func TestKeyNeedsWriterGrant_WithoutAdministrators(t *testing.T) {
	dir := t.TempDir() // made, and removed, with the full token
	disableAdministrators(t)

	grant, err := keyNeedsWriterGrant()
	if err != nil {
		t.Fatal(err)
	}
	if !grant {
		t.Fatal("keyNeedsWriterGrant = false without Administrators")
	}
	path := filepath.Join(dir, "worker.nk")
	if err := WriteSecret(path, []byte("SEED")); err != nil {
		t.Fatalf("WriteSecret: %v", err)
	}
	if ok, err := IsRestricted(path); err != nil || !ok {
		t.Errorf("IsRestricted = %v, %v", ok, err)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package fsutil

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileAllAccess is FILE_ALL_ACCESS (winnt.h): STANDARD_RIGHTS_REQUIRED |
// SYNCHRONIZE | 0x1FF, the specific-rights spelling of full control.
//
// It is not windows.GENERIC_ALL. Windows canonicalizes an inheritable ACE
// carrying generic bits by splitting it in two (a non-inheritable effective
// ACE with the mapped specific rights, plus an inherit-only ACE keeping the
// generic bits), so three entries would land on disk as six, with the same
// effective access but an ACL no reader would recognize as the three-trustee
// one this file builds. internal/worker/isolation's acl_windows.go uses
// specific rights for the same reason; the two stay separate because they
// grant to different trustees (that package is admin-only; this one must
// include the writing user).
const fileAllAccess = windows.ACCESS_MASK(0x001F01FF)

// The ACE types (winnt.h) isRestricted reads that x/sys/windows does not name.
const (
	accessDeniedObjectACEType         = 6
	accessAllowedCallbackACEType      = 9
	accessDeniedCallbackACEType       = 10
	accessDeniedCallbackObjectACEType = 12
)

// secretDACL builds the protected DACL described in [WriteSecret]'s doc: full
// control for LocalSystem, BUILTIN\Administrators and, with grantWriter, the
// current process user.
//
// A writer without Administrators needs the grant: `sqi-server tls init`
// writes ca.key and the running server reads it, and omitting the writer would
// lock a non-administrator service account out of its own key, which POSIX 0600
// does not do. internal/worker/isolation's adminOnlyDACL has no such grant.
func secretDACL(grantWriter bool) (*windows.ACL, error) {
	entries := make([]windows.EXPLICIT_ACCESS, 0, 3)

	if grantWriter {
		user, err := currentUserSID()
		if err != nil {
			return nil, err
		}
		entries = append(entries, explicitFullControl(user))
	}

	for _, wk := range []windows.WELL_KNOWN_SID_TYPE{
		windows.WinLocalSystemSid,
		windows.WinBuiltinAdministratorsSid,
	} {
		sid, err := windows.CreateWellKnownSid(wk)
		if err != nil {
			return nil, fmt.Errorf("well-known SID: %w", err)
		}
		entries = append(entries, explicitFullControl(sid))
	}

	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return nil, fmt.Errorf("build secret DACL: %w", err)
	}
	return acl, nil
}

// keyNeedsWriterGrant reports whether a key written now must grant its writer:
// it need not when this process has Administrators enabled, as an elevated
// administrator or a service running as one does, because that entry already
// covers it. A grant to the writer would then only name an account that a
// service reading the key under another one refuses.
func keyNeedsWriterGrant() (bool, error) {
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false, fmt.Errorf("well-known SID: %w", err)
	}
	// The zero token is the effective one of the calling thread.
	member, err := windows.Token(0).IsMember(admins)
	if err != nil {
		return false, fmt.Errorf("check Administrators membership: %w", err)
	}
	return !member, nil
}

// currentUserSID is the account this process runs as.
func currentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("current token user: %w", err)
	}
	return user.User.Sid, nil
}

// explicitFullControl builds one inheritable full-control entry for sid.
func explicitFullControl(sid *windows.SID) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: fileAllAccess,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

// applyProtectedDACL replaces h's DACL with acl and marks it protected, which
// strips every inherited ACE. Without the protected flag the object keeps
// whatever its parent grants (typically BUILTIN\Users) and these entries
// would only add to it, leaving the key readable by the accounts this is
// meant to exclude.
func applyProtectedDACL(h windows.Handle, acl *windows.ACL) error {
	err := windows.SetSecurityInfo(
		h,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, acl, nil,
	)
	if err != nil {
		return fmt.Errorf("set protected DACL: %w", err)
	}
	return nil
}

// createSecret creates path with the restricted DACL already applied.
//
// WRITE_DAC and READ_CONTROL are requested on the create call, not added
// later: Windows fixes a handle's access rights at open time and nothing done
// to an open handle can widen them, so a handle opened with GENERIC_WRITE
// alone could never apply a DACL afterwards. Asking via a second, path-based
// open instead would reintroduce a swap window (the same reasoning
// internal/worker/isolation's createExclusiveFile records).
//
// FILE_FLAG_OPEN_REPARSE_POINT means an entry already at path is opened
// itself rather than followed, so a planted symlink or junction cannot
// redirect the key elsewhere. CREATE_ALWAYS (not CREATE_NEW) because
// WriteSecret replaces an existing file; combined with the reparse flag, an
// attacker-planted link is truncated in place rather than written through.
func createSecret(path string) (*os.File, error) {
	grantWriter, err := keyNeedsWriterGrant()
	if err != nil {
		return nil, err
	}
	return openSecret(path, windows.CREATE_ALWAYS, grantWriter)
}

// createSecretExclusive is [createSecret] for a path that must not exist yet:
// CREATE_NEW fails with ERROR_FILE_EXISTS, which matches fs.ErrExist, rather
// than truncating.
func createSecretExclusive(path string) (*os.File, error) {
	return openSecret(path, windows.CREATE_NEW, true)
}

// openSecret creates path with the given creation disposition, WRITE_DAC
// requested on the create, and the restricted DACL applied before it returns.
// grantWriter is as for [secretDACL].
func openSecret(path string, disposition uint32, grantWriter bool) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("encode path: %w", err)
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_WRITE|windows.WRITE_DAC|windows.READ_CONTROL,
		0, // no sharing: nothing else reads a key while it is being written
		nil,
		disposition,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	// Apply before returning, so the caller's first write lands in a file that
	// is already restricted rather than one still carrying inherited access.
	if err := applySecretDACL(f, grantWriter); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// restrictSecret applies the restricted DACL, granting the writer, to an
// already-open file.
//
// The handle must have been opened with WRITE_DAC (see createSecret). A
// caller that created its own descriptor with os.CreateTemp gets only
// GENERIC_READ|GENERIC_WRITE and cannot use this; use createSecret, or accept
// that the ACL must be set by path. internal/brokerauth writes its temporary
// seed file through WriteSecret, and so through createSecret.
func restrictSecret(f *os.File) error {
	return applySecretDACL(f, true)
}

// applySecretDACL applies [secretDACL] to an already-open file.
func applySecretDACL(f *os.File, grantWriter bool) error {
	acl, err := secretDACL(grantWriter)
	if err != nil {
		return err
	}
	return applyProtectedDACL(windows.Handle(f.Fd()), acl)
}

// mkdirSecret creates dir and applies the restricted DACL to it.
//
// The ACL is applied after creation rather than through a SECURITY_ATTRIBUTES
// on CreateDirectory. The window holds nothing: a directory is created with
// no contents, so there is nothing inside it to disclose until the caller
// writes, and every write this package performs carries its own per-file
// DACL regardless of what the directory grants.
func mkdirSecret(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	acl, err := secretDACL(true)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return fmt.Errorf("encode path: %w", err)
	}
	h, err := windows.CreateFile(
		p,
		windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return fmt.Errorf("open %s for ACL write: %w", dir, err)
	}
	defer windows.CloseHandle(h) //nolint:errcheck // best-effort close of a handle we are done with
	return applyProtectedDACL(h, acl)
}

// isRestricted reports whether path's DACL grants access to nobody beyond the
// owner, the current user and the administrative principals.
//
// It inspects trustees rather than computing effective access: the question a
// caller asks is "can an ordinary local account read this key", and a granting
// ACE for any SID outside the sanctioned set is what would make that true. A
// conditional entry counts as granting whether or not its condition holds, and
// an entry that is neither a plain or conditional allow nor a deny fails the
// check. A DACL that is not protected fails outright: inherited ACEs are the
// permissive grants this exists to exclude, and an unprotected DACL means
// whatever the parent grants applies whether or not it appears here.
func isRestricted(path string) (bool, error) {
	sd, err := windows.GetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.OWNER_SECURITY_INFORMATION,
	)
	if err != nil {
		return false, err
	}
	control, _, err := sd.Control()
	if err != nil {
		return false, err
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		return false, nil
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return false, err
	}
	if dacl == nil {
		// A nil DACL grants everyone full control; an empty one grants
		// nobody. Only the former is a failure, and they are distinct.
		return false, nil
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return false, err
	}
	allowed, err := sanctionedSIDs(owner)
	if err != nil {
		return false, err
	}
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE, accessDeniedObjectACEType,
			accessDeniedCallbackACEType, accessDeniedCallbackObjectACEType:
			continue // a deny entry never widens access
		case windows.ACCESS_ALLOWED_ACE_TYPE, accessAllowedCallbackACEType:
			// Both lay out as ACCESS_ALLOWED_ACE up to the SID.
		default:
			return false, nil // its SID is elsewhere in the entry
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !allowed[sid.String()] {
			return false, nil
		}
	}
	return true, nil
}

// sanctionedSIDs is the set of trustees a restricted object may grant to: its
// own owner, the current process user, LocalSystem and BUILTIN\Administrators.
//
// The owner is included so the check answers correctly when it runs as someone
// else, such as an administrator auditing a service account's key. It does not
// stand for the account reading the file: one created in an elevated
// administrator session is owned by BUILTIN\Administrators, while it may grant
// the person who made it, so the current user is included as well. A file that
// grants both its owner and the current user therefore passes when the two
// differ.
func sanctionedSIDs(owner *windows.SID) (map[string]bool, error) {
	user, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{user.String(): true}
	if owner != nil {
		allowed[owner.String()] = true
	}
	for _, wk := range []windows.WELL_KNOWN_SID_TYPE{
		windows.WinLocalSystemSid,
		windows.WinBuiltinAdministratorsSid,
	} {
		sid, err := windows.CreateWellKnownSid(wk)
		if err != nil {
			return nil, fmt.Errorf("well-known SID: %w", err)
		}
		allowed[sid.String()] = true
	}
	return allowed, nil
}

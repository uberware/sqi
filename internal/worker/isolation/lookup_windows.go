// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package isolation

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/windows"
)

// golang.org/x/sys/windows has no wrapper for ImpersonateLoggedOnUser. Its
// RevertToSelf panics when the export cannot be found, which must not first
// come to light on a thread that is impersonating, so both are resolved here
// (mustResolve) before either is called.
var (
	procImpersonateLoggedOnUser = modAdvapi32.NewProc("ImpersonateLoggedOnUser")
	procRevertToSelf            = modAdvapi32.NewProc("RevertToSelf")
)

type lookupResult struct {
	path   string
	denied []string
	err    error
}

// findExecutable looks on a thread that impersonates the account. It returns
// when ctx ends even if a share does not answer; the thread then finishes on its
// own.
func findExecutable(ctx context.Context, cred *Credential, candidates []string) (path string, denied []string, err error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if cred.token == 0 {
		return "", nil, errZeroToken
	}
	started := make(chan error, 1)
	done := make(chan lookupResult, 1)
	go impersonatedLookup(cred.token, candidates, started, done)
	// Waited for whatever ctx does: after this the thread no longer uses the
	// token, which the session closes when it ends.
	if err := <-started; err != nil {
		return "", nil, err
	}
	select {
	case r := <-done:
		return r.path, r.denied, r.err
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
}

// impersonatedLookup runs lookAt on its own goroutine's thread as token's
// account. It reports on started whether the impersonation took hold, and then
// the result on done.
//
// The thread goes back to the pool only after a successful revert. Otherwise the
// goroutine ends with the thread still locked to it, and the runtime ends the
// thread, so no other goroutine ever runs as the account.
func impersonatedLookup(token windows.Token, candidates []string, started chan<- error, done chan<- lookupResult) {
	if err := errors.Join(mustResolve(procImpersonateLoggedOnUser), mustResolve(procRevertToSelf)); err != nil {
		started <- err
		return
	}
	runtime.LockOSThread()
	if err := callBool(procImpersonateLoggedOnUser, uintptr(token)); err != nil {
		runtime.UnlockOSThread()
		started <- err
		return
	}
	started <- nil
	r := lookAt(candidates)
	if err := callBool(procRevertToSelf); err != nil {
		done <- lookupResult{err: err}
		return
	}
	runtime.UnlockOSThread()
	done <- r
}

// lookAt is the search itself, with the rights of the calling thread.
// exec.LookPath applies PATHEXT, and mayExecute the file's permissions, which
// LookPath does not read on Windows.
func lookAt(candidates []string) lookupResult {
	var r lookupResult
	for _, candidate := range candidates {
		found, err := exec.LookPath(candidate)
		if err != nil {
			continue
		}
		if mayExecute(found) {
			r.path = found
			return r
		}
		r.denied = append(r.denied, found)
	}
	return r
}

// mayExecute reports whether the calling thread may open path for execution.
// Only a refusal counts as no: an app execution alias, for one, cannot be opened
// and still runs.
func mayExecute(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(name, windows.FILE_EXECUTE, shareAll, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return !errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	windows.CloseHandle(h) //nolint:errcheck // opened only to check access
	return true
}

// callBool calls a Win32 function that returns zero on failure.
func callBool(proc *windows.LazyProc, args ...uintptr) error {
	r1, _, e1 := proc.Call(args...)
	if r1 != 0 {
		return nil
	}
	// The error is a syscall.Errno even when no code was set (see logonUserW).
	var errno syscall.Errno
	if errors.As(e1, &errno) && errno != 0 {
		return fmt.Errorf("%s: %w", proc.Name, errno)
	}
	return fmt.Errorf("%s: failed with no error code", proc.Name)
}

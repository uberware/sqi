// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fault tags errors that are the worker's own fault rather than the
// task's, so the code that reports a failure can tell them apart. It imports
// only the standard library so the session and executor packages can share it.
package fault

import "errors"

type workerError struct {
	err error
	// ambiguous marks a failure that is reported as the worker's but may be
	// the job's (see [Ambiguous]).
	ambiguous bool
}

func (e *workerError) Error() string { return e.err.Error() }
func (e *workerError) Unwrap() error { return e.err }

// Worker marks err as caused by the worker. It returns nil for a nil err, and
// the result still matches err under [errors.Is].
func Worker(err error) error {
	if err == nil {
		return nil
	}
	return &workerError{err: err}
}

// Ambiguous marks err as a worker fault that the job may have caused instead:
// a task process that would not start (a missing executable fails the same
// way on every worker) or a run-as-user account the worker could not log on
// as. It is reported to the server as the worker's, which charges it to the
// job once a second worker fails the same way; the worker's own fault count
// ignores it. It returns nil for a nil err, and the result matches err under
// [errors.Is].
func Ambiguous(err error) error {
	if err == nil {
		return nil
	}
	return &workerError{err: err, ambiguous: true}
}

// IsWorker reports whether err, or any error it wraps, was marked by [Worker]
// or [Ambiguous].
func IsWorker(err error) bool {
	var w *workerError
	return errors.As(err, &w)
}

// IsAmbiguous reports whether err, or any error it wraps, was marked by
// [Ambiguous].
func IsAmbiguous(err error) bool {
	var w *workerError
	return errors.As(err, &w) && w.ambiguous
}

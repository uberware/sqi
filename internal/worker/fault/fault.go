// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fault tags errors that are the worker's own fault rather than the
// task's, so the code that reports a failure can tell them apart. It imports
// only the standard library so the session and executor packages can share it.
package fault

import "errors"

type workerError struct{ err error }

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

// IsWorker reports whether err, or any error it wraps, was marked by [Worker].
func IsWorker(err error) bool {
	var w *workerError
	return errors.As(err, &w)
}

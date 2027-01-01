// SPDX-License-Identifier: AGPL-3.0-or-later

package isolation

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// lookupTimeout bounds FindExecutable. Looking at files takes milliseconds
// unless a network share does not answer.
const lookupTimeout = 10 * time.Second

// FindExecutable returns the first of candidates, which are absolute paths,
// that cred's account can run, and "" when there is none. denied lists the files
// before it that the account can see but not run. A file the account cannot see
// is the same as one that is not there: it is in neither.
//
// The account's own rights decide, never the worker's, which would tell a job
// about files its account cannot see. An error therefore means the lookup did
// not run, and the caller must not look for itself instead.
func FindExecutable(ctx context.Context, cred *Credential, candidates []string) (path string, denied []string, err error) {
	if cred == nil {
		return "", nil, errors.New("isolation: find executable: no credential")
	}
	if len(candidates) == 0 {
		return "", nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	path, denied, err = findExecutable(ctx, cred, candidates)
	if err != nil {
		return "", nil, fmt.Errorf("isolation: look for a command with the run-as account's rights: %w", err)
	}
	return path, denied, nil
}

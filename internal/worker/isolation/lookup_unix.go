// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package isolation

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// lookupWaitDelay is how long a probe that has exited, or was told to stop, has
// to let go of its output.
const lookupWaitDelay = time.Second

// lookupScript prints "denied N" for each argument, counted from 0, that is a
// file this account may not execute, up to the first that it may, for which it
// prints "found N". The shell asks the kernel, so groups and ACLs count.
const lookupScript = `i=0
for c do
  if [ -f "$c" ]; then
    if [ -x "$c" ]; then echo "found $i"; exit 0; fi
    echo "denied $i"
  fi
  i=$((i+1))
done
exit 0`

// findExecutable asks a shell running as the account, since only a process with
// its uid, gid and groups has its rights.
func findExecutable(ctx context.Context, cred *Credential, candidates []string) (path string, denied []string, err error) {
	cmd := lookupCommand(ctx, candidates)
	if err := Apply(cmd, cred); err != nil {
		return "", nil, err
	}
	return runLookup(ctx, cmd, candidates)
}

// lookupCommand returns the probe for candidates. They are arguments, never part
// of the script, and the job's environment is not passed on, so nothing in the
// process is the job's to control.
func lookupCommand(ctx context.Context, candidates []string) *exec.Cmd {
	args := append([]string{"-c", lookupScript, "sh"}, candidates...)
	cmd := exec.CommandContext(ctx, "/bin/sh", args...)
	// The worker's working directory can be one the account may not enter.
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	// Out of the worker's process group, so a Ctrl-C meant for the worker does
	// not end the lookup of a task it lets finish.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = lookupWaitDelay
	return cmd
}

// runLookup runs the probe and reads its answer. It returns when ctx ends,
// whatever state the probe is in: a candidate on a dead mount can leave it stuck
// in the kernel, where not even a kill ends it. The goroutine then stays behind
// to reap it. Everything the goroutine uses is its own or never closed.
func runLookup(ctx context.Context, cmd *exec.Cmd, candidates []string) (path string, denied []string, err error) {
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	limit := len(candidates) * len(fmt.Sprintf("denied %d\n", len(candidates)))
	go func() {
		out := capLimitedWriter{limit: limit}
		cmd.Stdout = &out
		err := cmd.Run()
		done <- result{out.buf.String(), err}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
	}
	// Checked however the select ended: an answer from a probe that was being
	// stopped can be cut short, and would read as nothing found.
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if r.err != nil {
		return "", nil, r.err
	}
	return readLookup(r.out, candidates)
}

// readLookup reads the complete output of lookupScript for candidates.
func readLookup(out string, candidates []string) (path string, denied []string, err error) {
	for line := range strings.Lines(out) {
		verdict, index, _ := strings.Cut(strings.TrimSpace(line), " ")
		i, err := strconv.Atoi(index)
		if err != nil || i < 0 || i >= len(candidates) {
			return "", nil, fmt.Errorf("unexpected answer %q", line)
		}
		switch verdict {
		case "found":
			return candidates[i], denied, nil
		case "denied":
			denied = append(denied, candidates[i])
		default:
			return "", nil, fmt.Errorf("unexpected answer %q", line)
		}
	}
	return "", denied, nil
}

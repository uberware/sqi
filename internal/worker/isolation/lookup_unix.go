// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package isolation

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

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
	return cmd
}

// runLookup runs the probe and reads its answer.
func runLookup(ctx context.Context, cmd *exec.Cmd, candidates []string) (path string, denied []string, err error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, err
	}
	for line := range strings.Lines(out.String()) {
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

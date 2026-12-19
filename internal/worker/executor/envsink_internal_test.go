// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// countingHandler counts the lines it is handed.
type countingHandler struct {
	mu    sync.Mutex
	lines int
}

func (h *countingHandler) HandleLine(context.Context, string, string, string, string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines++
}

// TestEnvSink_WarnsOncePerStreamOnSplit pins that an environment line over
// 64 KiB is logged as split once per stream, as task output is, however many
// such lines the stream carries.
func TestEnvSink_WarnsOncePerStreamOnSplit(t *testing.T) {
	var logs bytes.Buffer
	out := &countingHandler{}
	e := &Executor{cfg: Config{EnvironmentOutput: out}, logger: slog.New(slog.NewTextHandler(&logs, nil))}
	sink := e.envSink(&protocol.AssignMsg{TaskID: "t", AttemptID: "a"})

	long := strings.Repeat("a", maxOutputLine+10)
	sink("s", "stdout", long)
	sink("s", "stdout", long)
	sink("s", "stderr", long)
	sink("s", "stdout", "short")

	const warning = "executor: environment output line over 64 KiB delivered in pieces"
	if n := strings.Count(logs.String(), warning); n != 2 {
		t.Errorf("logged the split warning %d times; want 2, one per stream\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "stream=stderr") || !strings.Contains(logs.String(), "stream=stdout") {
		t.Errorf("warnings do not name both streams:\n%s", logs.String())
	}
	if out.lines != 7 {
		t.Errorf("handler received %d lines; want 7 (three long lines in two pieces each, and one short)", out.lines)
	}
}

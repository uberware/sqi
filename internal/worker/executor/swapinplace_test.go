// SPDX-License-Identifier: AGPL-3.0-or-later

package executor_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/executor"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestExecutor_SwapInPlaceMapsPathParamsOnly pins what the swap_in_place
// delivery does: it maps the values of PATH-typed Param.<n> and Task.Param.<n>
// on whole path components, and rewrites nothing else in the command line.
// RawParam, STRING parameters and the template's own literal text keep the
// submitted text. Without swap_in_place, Param is unmapped.
func TestExecutor_SwapInPlaceMapsPathParamsOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX-style path rules")
	}
	mapped := "/mapped/in|/original/in|/original/label|/original/literal|/original2/near|/mapped/shot"
	unmapped := "/original/in|/original/in|/original/label|/original/literal|/original2/near|/original/shot"
	swap := []protocol.PathDelivery{{Kind: "swap_in_place"}, {Kind: "translation_file"}}
	noSwap := []protocol.PathDelivery{{Kind: "translation_file"}}

	tests := []struct {
		name       string
		exprJob    bool
		deliveries []protocol.PathDelivery
		want       string
	}{
		{"base spec with swap_in_place", false, swap, mapped},
		{"base spec without swap_in_place", false, noSwap, unmapped},
		{"EXPR with swap_in_place", true, swap, mapped},
		{"EXPR without swap_in_place", true, noSwap, unmapped},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capture := &captureOutput{}
			exec, nc, _ := newTestExecutor(t, capture)

			msg := makeAssign("args", nil)
			msg.EXPR = tc.exprJob
			msg.PathDeliveries = tc.deliveries
			msg.PathMap = []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: "/original", DestinationPath: "/mapped"}}
			msg.JobParameters = map[string]string{"In": "/original/in", "Label": "/original/label", "Near": "/original2/near"}
			msg.JobParameterTypes = map[string]string{"In": "PATH", "Label": "STRING", "Near": "PATH"}
			msg.Parameters = map[string]string{"Shot": "/original/shot"}
			msg.ParameterTypes = map[string]string{"Shot": "PATH"}
			msg.OnRun.Args = append(msg.OnRun.Args,
				"{{Param.In}}", "{{RawParam.In}}", "{{Param.Label}}", "/original/literal", "{{Param.Near}}", "{{Task.Param.Shot}}")

			if err := exec.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			waitForStatus(t, nc, 2, 20*time.Second)
			if last := nc.lastStatus(); last.Status != "succeeded" {
				t.Fatalf("terminal status = %q (%q), want succeeded", last.Status, last.Message)
			}

			var out []string
			for _, l := range capture.all() {
				out = append(out, l.line)
			}
			if got := strings.Join(out, "\n"); !strings.Contains(got, "-test.run=^$|"+tc.want) {
				t.Errorf("args = %q, want them to end %q", got, tc.want)
			}
		})
	}
}

// TestExecutor_SwapInPlaceMapsStagedParamsToScratch pins that a task maps PATH
// parameters with the effective rules, the staging rules included: a staged
// input reaches the task as its scratch path even when a storage-location rule
// also covers it, for base-spec and EXPR jobs. RawParam keeps the submitted
// path.
func TestExecutor_SwapInPlaceMapsStagedParamsToScratch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX-style path rules")
	}
	for _, exprJob := range []bool{false, true} {
		t.Run(map[bool]string{false: "base spec", true: "EXPR"}[exprJob], func(t *testing.T) {
			src := filepath.Join(t.TempDir(), "in.txt")
			if err := os.WriteFile(src, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			scratch := t.TempDir()
			capture := &captureOutput{}
			exec, nc, _ := buildTestExecutor(t, capture, fmtres.ExprLimits{}, executor.Config{
				StagingDefaults: true, StagingScratchDir: scratch,
			})

			msg := makeAssign("args", nil)
			msg.EXPR = exprJob
			msg.PathDeliveries = []protocol.PathDelivery{{Kind: "stage_locally"}, {Kind: "swap_in_place"}}
			msg.Staging = []protocol.StageEntry{{Path: src, Direction: "IN", ObjectType: "FILE"}}
			msg.PathMap = []protocol.PathMapRule{{SourcePathFormat: "POSIX", SourcePath: filepath.Dir(src), DestinationPath: "/elsewhere"}}
			msg.JobParameters = map[string]string{"In": src}
			msg.JobParameterTypes = map[string]string{"In": "PATH"}
			msg.OnRun.Args = append(msg.OnRun.Args, "{{Param.In}}", "{{RawParam.In}}")

			if err := exec.Dispatch(context.Background(), msg); err != nil {
				t.Fatalf("Dispatch: %v", err)
			}
			waitForStatus(t, nc, 2, 20*time.Second)
			if last := nc.lastStatus(); last.Status != "succeeded" {
				t.Fatalf("terminal status = %q (%q), want succeeded", last.Status, last.Message)
			}

			var args []string
			for _, l := range capture.all() {
				if rest, ok := strings.CutPrefix(l.line, "-test.run=^$|"); ok {
					args = strings.Split(rest, "|")
				}
			}
			if len(args) != 2 {
				t.Fatalf("args = %q, want the mapped and raw values", args)
			}
			if !strings.HasPrefix(args[0], scratch+string(filepath.Separator)) {
				t.Errorf("Param.In = %q, want a path under the scratch dir %q", args[0], scratch)
			}
			if args[1] != src {
				t.Errorf("RawParam.In = %q, want %q", args[1], src)
			}
		})
	}
}

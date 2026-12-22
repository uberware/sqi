// SPDX-License-Identifier: AGPL-3.0-or-later

package fmtres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/worker/fmtres"
	"github.com/uberware/sqi/internal/worker/protocol"
)

// TestPhase3_StopsWhenTheContextIsDone pins that every phase-3 entry point
// passes its context to the evaluations it runs, so a canceled task stops
// evaluating instead of finishing an assignment of up to tens of thousands of
// positions first. Each case's input evaluates at least one expression.
func TestPhase3_StopsWhenTheContextIsDone(t *testing.T) {
	pathMsg := func() *protocol.AssignMsg {
		return &protocol.AssignMsg{
			JobParameters:     map[string]string{"Scene": "/mnt/shared/shot.ma"},
			JobParameterTypes: map[string]string{"Scene": "PATH"},
			PathMap: []protocol.PathMapRule{
				{SourcePathFormat: "POSIX", SourcePath: "/mnt/shared", DestinationPath: "/local"},
			},
		}
	}
	tests := map[string]func(ctx context.Context) error{
		"TaskSymbols": func(ctx context.Context) error {
			_, err := fmtres.TaskSymbols(ctx, pathMsg(), pathMsg().PathMap, "/work", "", false, nil)
			return err
		},
		"EnvSymbols": func(ctx context.Context) error {
			_, err := fmtres.EnvSymbols(ctx, pathMsg(), pathMsg().PathMap, &protocol.AssignEnvironment{Name: "E"}, "/work", "", false, nil)
			return err
		},
		"ApplyTaskLet": func(ctx context.Context) error {
			msg := &protocol.AssignMsg{StepScriptLet: []string{"x = 1 + 1"}}
			return fmtres.ApplyTaskLet(ctx, msg, expr.MapSymbols{}, nil, nil)
		},
		"ApplyEnvLet": func(ctx context.Context) error {
			env := &protocol.AssignEnvironment{Name: "E", Let: []string{"x = 1 + 1"}}
			return fmtres.ApplyEnvLet(ctx, env, expr.MapSymbols{}, nil, nil)
		},
		"ResolveActionExpr": func(ctx context.Context) error {
			_, err := fmtres.ResolveActionExpr(ctx, &protocol.Action{Command: "{{ 1 + 1 }}"}, expr.MapSymbols{}, nil, nil)
			return err
		},
		"ResolveEmbeddedFilesExpr": func(ctx context.Context) error {
			files := []protocol.EmbeddedFile{{Name: "f", Data: "{{ 1 + 1 }}"}}
			_, err := fmtres.ResolveEmbeddedFilesExpr(ctx, files, expr.MapSymbols{}, nil, nil)
			return err
		},
		"ResolveVarsExpr": func(ctx context.Context) error {
			_, err := fmtres.ResolveVarsExpr(ctx, map[string]string{"A": "{{ 1 + 1 }}"}, expr.MapSymbols{}, nil, nil)
			return err
		},
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			if err := run(t.Context()); err != nil {
				t.Fatalf("with a live context: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := run(ctx); !errors.Is(err, expr.ErrCanceled) {
				t.Errorf("with a canceled context: err = %v, want expr.ErrCanceled", err)
			}
		})
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"reflect"
	"testing"

	"github.com/uberware/sqi/internal/worker/pathmap"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestApplyDeliveries_FlagsAndEnv(t *testing.T) {
	lookup, err := pathmap.NewLookup([]protocol.PathMapRule{
		{SourcePath: "/projects", DestinationPath: "/mnt/cloud"},
	})
	if err != nil {
		t.Fatalf("NewLookup: %v", err)
	}
	action := &protocol.Action{Command: "render", Args: []string{"/projects/shot.ma"}}
	env := map[string]string{}
	deliveries := []protocol.PathDelivery{
		{Kind: "command_flags", Pattern: "--remap {src}={dest}"},
		{Kind: "environment", Variable: "PROJECT_ROOT"},
	}

	gotAction, gotEnv := applyDeliveries(deliveries, lookup, action, env)

	wantArgs := []string{"/projects/shot.ma", "--remap /projects=/mnt/cloud"}
	if !reflect.DeepEqual(gotAction.Args, wantArgs) {
		t.Errorf("Args = %v, want %v", gotAction.Args, wantArgs)
	}
	if gotEnv["PROJECT_ROOT"] != "/projects=/mnt/cloud" {
		t.Errorf("env PROJECT_ROOT = %q", gotEnv["PROJECT_ROOT"])
	}
}

// TestApplyDeliveries_EnvironmentNilEnv guards against a nil-map panic: when an
// assignment carries no OpenJD environment variables, the env map passed in is
// nil, and the environment delivery must allocate it rather than write to nil.
func TestApplyDeliveries_EnvironmentNilEnv(t *testing.T) {
	lookup, err := pathmap.NewLookup([]protocol.PathMapRule{
		{SourcePath: "/projects", DestinationPath: "/mnt/cloud"},
	})
	if err != nil {
		t.Fatalf("NewLookup: %v", err)
	}
	action := &protocol.Action{Command: "render", Args: []string{"/projects/shot.ma"}}
	deliveries := []protocol.PathDelivery{{Kind: "environment", Variable: "PROJECT_ROOT"}}

	// env is nil (no OpenJD environment variables in the assignment).
	_, gotEnv := applyDeliveries(deliveries, lookup, action, nil)

	if gotEnv["PROJECT_ROOT"] != "/projects=/mnt/cloud" {
		t.Errorf("env PROJECT_ROOT = %q, want /projects=/mnt/cloud", gotEnv["PROJECT_ROOT"])
	}
}

// TestApplyDeliveries_SwapInPlaceLeavesActionText pins that swap_in_place
// rewrites nothing in the resolved action: it maps PATH parameter values while
// they are filled in, so a path in the template's own text stays as written.
func TestApplyDeliveries_SwapInPlaceLeavesActionText(t *testing.T) {
	lookup, err := pathmap.NewLookup([]protocol.PathMapRule{
		{SourcePath: "/projects", DestinationPath: "/mnt/cloud"},
	})
	if err != nil {
		t.Fatalf("NewLookup: %v", err)
	}
	action := &protocol.Action{Command: "/projects/bin/render", Args: []string{"/projects/shot.ma"}}
	got, _ := applyDeliveries([]protocol.PathDelivery{{Kind: "swap_in_place"}, {Kind: "translation_file"}}, lookup, action, map[string]string{})
	if !reflect.DeepEqual(got, action) {
		t.Errorf("action = %+v, want it unchanged %+v", got, action)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package protocol_test

import (
	"testing"

	"github.com/uberware/sqi/internal/openjd/expr"
	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestAbsoluteRoot(t *testing.T) {
	for root, want := range map[string]struct {
		path string
		ok   bool
	}{
		"/mnt/nas":    {"/mnt/nas", true},
		`\\nas\share`: {`\\nas\share`, true},
		"P:":          {`P:\`, true},
		"p:/x":        {"p:/x", true},
		`P:x`:         {`P:x`, false},
		"s3://b/x":    {"s3://b/x", true},
		"projects":    {"projects", false},
		`\projects`:   {`\projects`, false},
		"":            {"", false},
	} {
		if got, ok := protocol.AbsoluteRoot(root); got != want.path || ok != want.ok {
			t.Errorf("AbsoluteRoot(%q) = %q, %v; want %q, %v", root, got, ok, want.path, want.ok)
		}
	}
}

// A drive's root, unlike the bare drive, is the source of the paths on it.
func TestAbsoluteRoot_DriveMaps(t *testing.T) {
	root, _ := protocol.AbsoluteRoot("P:")
	rules := []expr.PathMapRule{{SourceFormat: expr.PathMapWindows, SourcePath: root, DestinationPath: "/mnt/p"}}
	got, ok := expr.MapPath(`P:\show\a.ma`, rules, expr.PathPOSIX)
	if !ok || got != "/mnt/p/show/a.ma" {
		t.Errorf("MapPath = %q, %v; want /mnt/p/show/a.ma", got, ok)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package version

import (
	"bytes"
	"testing"

	"github.com/uberware/sqi/internal/worker/protocol"
)

func TestFprint(t *testing.T) {
	var b bytes.Buffer
	Fprint(&b, "sqi-test")
	want := "sqi-test " + Version + "\n" +
		"  commit:   " + Commit + "\n" +
		"  built:    " + BuildDate + "\n" +
		"  go:       " + GoVersion + "\n" +
		"  protocol: " + protocol.ProtocolVersion + "\n"
	if got := b.String(); got != want {
		t.Errorf("Fprint wrote\n%s\nwant\n%s", got, want)
	}
}

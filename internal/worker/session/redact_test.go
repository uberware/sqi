// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"context"
	"slices"
	"testing"

	"github.com/uberware/sqi/internal/worker/openjd"
)

func TestRedact_EveryFormOfAValue(t *testing.T) {
	s := &Session{}
	s.redact(openjd.EnvOp{
		Kind: openjd.EnvOpSet, Name: "K", Redacted: true,
		Value: "line-one\r\nline-two\n}\n", Raw: `line-one\r\nline-two\n}\n`,
	})
	for in, want := range map[string]string{
		`raw line-one\r\nline-two\n}\n end`: "raw <redacted> end",
		"got line-one":                      "got <redacted>",
		"got line-two":                      "got <redacted>",
		"func() { }":                        "func() { }", // a line under 4 characters is not registered alone
	} {
		if got := s.ScrubRedacted(in); got != want {
			t.Errorf("ScrubRedacted(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestRedact_RegistersNothing(t *testing.T) {
	for name, op := range map[string]openjd.EnvOp{
		"empty value":  {Kind: openjd.EnvOpSet, Name: "K", Redacted: true},
		"not redacted": {Kind: openjd.EnvOpSet, Name: "K", Value: "plain", Raw: "plain"},
		"unset":        {Kind: openjd.EnvOpUnset, Name: "K"},
	} {
		s := &Session{}
		s.redact(op)
		if len(s.redactedValues) != 0 {
			t.Errorf("%s: registered %v; want nothing", name, s.redactedValues)
		}
	}
}

func TestScrubRedacted_LongestValueFirst(t *testing.T) {
	s := &Session{redactedValues: map[string]bool{"abcd": true, "abcdefgh": true}}
	for range 50 { // map order varies
		if got := s.ScrubRedacted("x abcdefgh y"); got != "x <redacted> y" {
			t.Fatalf("ScrubRedacted = %q; a shorter value left part of a longer one", got)
		}
	}
}

func TestTaskLogNote(t *testing.T) {
	rec := &recordingSink{}
	s := &Session{ID: "sess", output: rec.sink, redactedValues: map[string]bool{"hunter2": true}}
	s.taskLogNote("saw hunter2")
	want := []sinkRecord{{sessionID: "sess", stream: "stderr", line: "sqi: saw <redacted>"}}
	if got := rec.all(); !slices.Equal(got, want) {
		t.Errorf("sink records = %+v; want %+v", got, want)
	}
	(&Session{}).taskLogNote("no sink") // must not panic
}

func TestActionLineHandler_WarningFollowsItsLine(t *testing.T) {
	rec := &recordingSink{}
	s := &Session{ID: "sess", output: rec.sink}
	s.actionLineHandler(context.Background(), nopLogger())("stdout", "openjd_env: NOVALUE")
	want := []sinkRecord{
		{sessionID: "sess", stream: "stdout", line: "openjd_env: NOVALUE"},
		{sessionID: "sess", stream: "stderr", line: "sqi: ignored a malformed openjd_env line: want NAME=value"},
	}
	if got := rec.all(); !slices.Equal(got, want) {
		t.Errorf("sink records = %+v; want %+v", got, want)
	}
}

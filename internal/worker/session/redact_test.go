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

// A redacted value shorter than a line of a multi-line value is still scrubbed
// without the whitespace around it: output rarely carries that whitespace.
func TestRedact_ShortValueWithSurroundingSpace(t *testing.T) {
	for _, tc := range []struct{ value, raw, in, want string }{
		{value: "123\n", raw: `123\n`, in: "pin is 123", want: "pin is <redacted>"},
		{value: "  ab  ", raw: "  ab  ", in: "ab", want: "<redacted>"},
	} {
		s := &Session{}
		s.redact(openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "PIN", Redacted: true, Value: tc.value, Raw: tc.raw})
		if got := s.ScrubRedacted(tc.in); got != tc.want {
			t.Errorf("value %q: ScrubRedacted(%q) = %q; want %q", tc.value, tc.in, got, tc.want)
		}
	}
}

// The value's printed text is scrubbed on its own, even when the directive
// wrote the separator as an escape and the value holds a literal '='.
func TestActionLineHandler_ScrubsQuotedTextAfterEscapedSeparator(t *testing.T) {
	s := &Session{ID: "sess"}
	s.actionLineHandler(context.Background(), nopLogger(), nil)("stdout", `openjd_redacted_env: "K\u003dsec\"ret=zz"`)
	if got, want := s.ScrubRedacted(`printed sec\"ret=zz`), "printed <redacted>"; got != want {
		t.Errorf("ScrubRedacted = %q; want %q", got, want)
	}
}

// A task's directive is redacted and its value registered, but it sets no
// variable, even while an environment is entered.
func TestScrubTaskLine(t *testing.T) {
	const hidden = "openjd_redacted_env: " + redactedPlaceholder
	for _, tc := range []struct{ name, stream, line, want, later, wantLater string }{
		{"plain", "stdout", "openjd_redacted_env: K=hunter2", "openjd_redacted_env: K=" + redactedPlaceholder, "x hunter2", "x " + redactedPlaceholder},
		{"JSON", "stdout", `openjd_redacted_env: "K=a\"b"`, "openjd_redacted_env: K=" + redactedPlaceholder, `a"b a\"b`, redactedPlaceholder + " " + redactedPlaceholder},
		{"malformed", "stdout", "openjd_redacted_env: hunter2", hidden, "x", "x"},
		{"on stderr", "stderr", "openjd_redacted_env: K=hunter2", hidden, "x", "x"},
		{"openjd_env", "stdout", "openjd_env: K=v", "openjd_env: K=v", "v", "v"},
		{"malformed openjd_env", "stdout", "openjd_env: K", "openjd_env: K", "K", "K"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingSink{}
			s := &Session{ID: "sess", output: rec.sink, layers: []*envLayer{{}}}
			if got := s.ScrubTaskLine(context.Background(), nopLogger(), tc.stream, tc.line); got != tc.want {
				t.Errorf("ScrubTaskLine(%q) = %q; want %q", tc.line, got, tc.want)
			}
			if got := s.ScrubTaskLine(context.Background(), nopLogger(), "stderr", tc.later); got != tc.wantLater {
				t.Errorf("later line %q became %q; want %q", tc.later, got, tc.wantLater)
			}
			if env := s.ActionEnv(); len(env) != 0 {
				t.Errorf("the task set variables: %v", env)
			}
			if got := rec.all(); len(got) != 0 {
				t.Errorf("the environment output sink received %+v; want nothing", got)
			}
		})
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

func TestRedact_RegistersAValueOnce(t *testing.T) {
	s := &Session{}
	for _, value := range []string{"same\nlonger\nsame", "same", "longer"} {
		s.redact(openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "K", Redacted: true, Value: value, Raw: value})
	}
	if want := []string{"same\nlonger\nsame", "longer", "same"}; !slices.Equal(s.redactedValues, want) {
		t.Errorf("registered %q; want %q", s.redactedValues, want)
	}
}

func TestScrubRedacted_LongestValueFirst(t *testing.T) {
	s := &Session{}
	for _, value := range []string{"abcd", "abcdefgh", "abcdef"} {
		s.redact(openjd.EnvOp{Kind: openjd.EnvOpSet, Name: "K", Redacted: true, Value: value, Raw: value})
	}
	if got := s.ScrubRedacted("x abcdefgh y"); got != "x <redacted> y" {
		t.Errorf("ScrubRedacted = %q; a shorter value left part of a longer one", got)
	}
}

func TestTaskLogNote(t *testing.T) {
	rec := &recordingSink{}
	s := &Session{ID: "sess", output: rec.sink, redactedValues: []string{"hunter2"}}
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
	s.actionLineHandler(context.Background(), nopLogger(), nil)("stdout", "openjd_env: NOVALUE")
	want := []sinkRecord{
		{sessionID: "sess", stream: "stdout", line: "openjd_env: NOVALUE"},
		{sessionID: "sess", stream: "stderr", line: "sqi: ignored a malformed openjd_env line: want NAME=value"},
	}
	if got := rec.all(); !slices.Equal(got, want) {
		t.Errorf("sink records = %+v; want %+v", got, want)
	}
}

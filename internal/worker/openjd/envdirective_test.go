// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"strings"
	"testing"
)

func TestParseEnvDirective(t *testing.T) {
	tests := []struct {
		name         string
		line         string
		wantFound    bool
		wantErr      string // substring of the error; empty for none
		wantKind     EnvOpKind
		wantName     string
		wantVal      string
		wantRaw      string
		wantRedacted bool
	}{
		{
			name:      "valid set",
			line:      "openjd_env: FOO=bar",
			wantFound: true,
			wantKind:  EnvOpSet,
			wantName:  "FOO",
			wantVal:   "bar",
			wantRaw:   "bar",
		},
		{
			name:         "valid redacted set",
			line:         "openjd_redacted_env: SECRET=shh",
			wantFound:    true,
			wantKind:     EnvOpSet,
			wantName:     "SECRET",
			wantVal:      "shh",
			wantRaw:      "shh",
			wantRedacted: true,
		},
		{
			name:      "valid unset",
			line:      "openjd_unset_env: FOO",
			wantFound: true,
			wantKind:  EnvOpUnset,
			wantName:  "FOO",
		},
		{
			name:      "value contains equals (split on first)",
			line:      "openjd_env: URL=a=b=c",
			wantFound: true,
			wantKind:  EnvOpSet,
			wantName:  "URL",
			wantVal:   "a=b=c",
			wantRaw:   "a=b=c",
		},
		{
			name:      "leading and trailing whitespace",
			line:      "  openjd_env:  FOO=bar  ",
			wantFound: true,
			wantKind:  EnvOpSet,
			wantName:  "FOO",
			wantVal:   "bar",
			wantRaw:   "bar",
		},
		{
			name:      "underscore-prefixed name is valid",
			line:      "openjd_env: _PRIVATE=1",
			wantFound: true,
			wantKind:  EnvOpSet,
			wantName:  "_PRIVATE",
			wantVal:   "1",
			wantRaw:   "1",
		},
		{
			name:      "name starting with digit is invalid",
			line:      "openjd_env: 1FOO=bar",
			wantFound: true,
			wantErr:   "variable name",
		},
		{
			name:      "name with dash is invalid",
			line:      "openjd_env: FO-O=bar",
			wantFound: true,
			wantErr:   "variable name",
		},
		{
			name:      "empty name is invalid",
			line:      "openjd_env: =bar",
			wantFound: true,
			wantErr:   "variable name",
		},
		{
			name:      "set without equals is invalid",
			line:      "openjd_env: FOO",
			wantFound: true,
			wantErr:   "want NAME=value",
		},
		{
			name:      "unset with invalid name",
			line:      "openjd_unset_env: 1BAD",
			wantFound: true,
			wantErr:   "variable name",
		},
		{
			name:      "unset with empty name",
			line:      "openjd_unset_env: ",
			wantFound: true,
			wantErr:   "variable name",
		},
		{
			name: "non-directive line",
			line: "hello world",
		},
		{
			name: "unrecognized openjd prefix",
			line: "openjd_progress: 50",
		},
		{
			name: "empty line",
			line: "",
		},
		{name: "JSON form", line: `openjd_env: "PATH=/a:/b"`, wantFound: true, wantName: "PATH", wantVal: "/a:/b", wantRaw: "/a:/b"},
		{name: "JSON form, escaped newline", line: `openjd_env: "KEY=one\ntwo"`, wantFound: true, wantName: "KEY", wantVal: "one\ntwo", wantRaw: `one\ntwo`},
		{name: "JSON form, redacted", line: `openjd_redacted_env: "T=a\"b"`, wantFound: true, wantRedacted: true, wantName: "T", wantVal: `a"b`, wantRaw: `a\"b`},
		{name: "JSON form, empty value", line: `openjd_env: "K="`, wantFound: true, wantName: "K"},
		{name: "JSON form, separator escaped", line: `openjd_env: "K\u003dv"`, wantFound: true, wantName: "K", wantVal: "v", wantRaw: "v"},
		{name: "JSON form, separator escaped, '=' in the value", line: `openjd_env: "K\u003dsec\"ret=zz"`, wantFound: true, wantName: "K", wantVal: `sec"ret=zz`, wantRaw: `sec\"ret=zz`},
		{name: "JSON form, separator escaped in upper case", line: `openjd_env: "\u004b\u003Da=b"`, wantFound: true, wantName: "K", wantVal: "a=b", wantRaw: "a=b"},
		{name: "JSON form, not closed", line: `openjd_env: "K=v`, wantFound: true, wantErr: "one JSON string"},
		{name: "JSON form, text after it", line: `openjd_env: "K=v" x`, wantFound: true, wantErr: "one JSON string"},
		{name: "JSON form, no equals", line: `openjd_env: "K"`, wantFound: true, wantErr: "want NAME=value"},
		{name: "JSON form, bad name", line: `openjd_env: "1K=v"`, wantFound: true, wantErr: "variable name"},
		{name: "JSON form, NUL", line: `openjd_env: "K=a\u0000b"`, wantFound: true, wantErr: "NUL"},
		{name: "plain form, NUL", line: "openjd_env: K=a\x00b", wantFound: true, wantErr: "NUL"},
		{name: "quotes inside a plain value stay", line: `openjd_env: K="v"`, wantFound: true, wantName: "K", wantVal: `"v"`, wantRaw: `"v"`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			op, found, err := ParseEnvDirective(tc.line)
			if found != tc.wantFound {
				t.Fatalf("ParseEnvDirective(%q) found = %v; want %v", tc.line, found, tc.wantFound)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ParseEnvDirective(%q) err = %v; want one containing %q", tc.line, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseEnvDirective(%q) err = %v; want none", tc.line, err)
			}
			if !tc.wantFound {
				return
			}
			if op.Kind != tc.wantKind {
				t.Errorf("Kind = %v; want %v", op.Kind, tc.wantKind)
			}
			if op.Name != tc.wantName {
				t.Errorf("Name = %q; want %q", op.Name, tc.wantName)
			}
			if op.Value != tc.wantVal {
				t.Errorf("Value = %q; want %q", op.Value, tc.wantVal)
			}
			if op.Raw != tc.wantRaw {
				t.Errorf("Raw = %q; want %q", op.Raw, tc.wantRaw)
			}
			if op.Redacted != tc.wantRedacted {
				t.Errorf("Redacted = %v; want %v", op.Redacted, tc.wantRedacted)
			}
		})
	}
}

func TestParseEnvDirective_ErrorsNeverQuoteTheLine(t *testing.T) {
	for _, line := range []string{
		`openjd_redacted_env: hunter2`,
		`openjd_redacted_env: "K=hunter2`,
		`openjd_redacted_env: MY-K=hunter2`,
	} {
		_, _, err := ParseEnvDirective(line)
		if err == nil {
			t.Errorf("ParseEnvDirective(%q) err = nil; want an error", line)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ParseEnvDirective(%q) err = %q; it quotes the line", line, err)
		}
	}
}

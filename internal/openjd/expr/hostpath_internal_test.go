// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"slices"
	"strings"
	"testing"
)

// TestHostPathFormatUnknown pins the Expression Language's "Path Format" rule
// for a check made before the worker host is known: path() and
// apply_path_mapping() of any argument are unresolved[path], with_number() on
// a string is unresolved[string], and everything computed from them stays
// unresolved, so a literal path's properties are not checked.
func TestHostPathFormatUnknown(t *testing.T) {
	tests := []struct{ name, src, wantType string }{
		{"path of a string", `path("C:\\a\\5")`, "unresolved[path]"},
		{"path of a list", `path(["C:", "a"])`, "unresolved[path]"},
		{"path of an empty list", `path([])`, "unresolved[path]"},
		{"apply_path_mapping of a string", `apply_path_mapping("C:\\a\\5")`, "unresolved[path]"},
		{"property of a literal path", `int(path("C:\\a\\5").name)`, "unresolved[int]"},
		{"index past a POSIX path's parts", `path("C:\\a\\b").parts[2]`, "unresolved[string]"},
		{"relative_to of unrelated paths", `path("/a/b").relative_to(path("/x/y"))`, "unresolved[path]"},
		{"with_number on a path", `path("/out/file_%099d.exr").with_number(1)`, "unresolved[path]"},
		{"with_number on a string", `with_number("/out/file_%099d.exr", 1)`, "unresolved[string]"},
		// bool() of a path always fails, so its result type is noreturn; the
		// failure is reported when the expression runs on the worker.
		{"bool of a literal path", `bool(path("/tmp"))`, "unresolved[noreturn]"},
		{"string functions stay concrete", `upper("c:\\a")`, "string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v, err := Eval(tc.src, nil, TAny, WithHostPathFormatUnknown())
			if err != nil {
				t.Fatalf("Eval(%s): %v", tc.src, err)
			}
			if got := v.Type.String(); got != tc.wantType {
				t.Errorf("Eval(%s) type = %s, want %s", tc.src, got, tc.wantType)
			}
		})
	}
}

// TestHostPathFormatUnknown_ReportsTypeErrors pins that the rule leaves type
// errors in place: only the value a literal path gives is unknown.
func TestHostPathFormatUnknown_ReportsTypeErrors(t *testing.T) {
	tests := []struct{ name, src, wantErr string }{
		{"string method on a path", `path("/a").startswith("/")`, "startswith"},
		{"path of an int", `path(5)`, "path"},
		{"with_number with a string number", `with_number("/out/f_%04d.exr", "1")`, "with_number"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Eval(tc.src, nil, TAny, WithHostPathFormatUnknown())
			if err == nil {
				t.Fatalf("Eval(%s): no error, want one naming %q", tc.src, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Eval(%s) error = %v, want it to name %q", tc.src, err, tc.wantErr)
			}
		})
	}
}

// TestHostPathFormatUnknown_DefaultIsConcrete pins that without the option a
// literal path is evaluated with POSIX semantics, as in TEMPLATE scope.
func TestHostPathFormatUnknown_DefaultIsConcrete(t *testing.T) {
	if _, err := Eval(`int(path("C:\\a\\5").name)`, nil, TAny); err == nil {
		t.Fatal(`int(path("C:\\a\\5").name) with POSIX semantics: no error, want one`)
	}
}

// TestHostPathFormat_MarkedShapes pins which function signatures are marked
// HostPathFormat: every one that reads a string as a filesystem path. A new
// such signature must be marked, or a host-context check made before the
// worker host is known evaluates it with POSIX semantics.
func TestHostPathFormat_MarkedShapes(t *testing.T) {
	want := []string{
		"apply_path_mapping(string)",
		"path(list[nulltype])",
		"path(list[string])",
		"path(string)",
		"with_number(string, int)",
	}
	var got []string
	for name, shapes := range functionShapes {
		for _, s := range shapes {
			if !s.HostPathFormat {
				continue
			}
			params := make([]string, len(s.Params))
			for i, p := range s.Params {
				params[i] = p.String()
			}
			got = append(got, name+"("+strings.Join(params, ", ")+")")
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("HostPathFormat shapes = %q, want %q", got, want)
	}
}

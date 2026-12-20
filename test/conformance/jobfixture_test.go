// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance_test

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/uberware/sqi/test/conformance"
)

// writeFixture writes body as base/jobs/<name> under a fresh suite root and
// returns the root and the fixture's path relative to it.
func writeFixture(t *testing.T, name, body string) (root, rel string) {
	t.Helper()
	root = t.TempDir()
	rel = "base/jobs/" + name
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, rel
}

const minimalTemplate = `template:
  specificationVersion: jobtemplate-2023-09
  name: J
  steps:
  - name: S
    script:
      actions:
        onRun:
          command: python
          args: ["-c", "print('x')"]
`

func TestSubmittedParameters_KeepsYAMLText(t *testing.T) {
	src := `A: 1.0
B: 0.00001
C: 1e+20
D: "007"
E: 5
L: [2, 1.0e+20, "x"]
`
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(src), &node); err != nil {
		t.Fatal(err)
	}
	got, raw, err := conformance.SubmittedParameters(&node)
	if err != nil {
		t.Fatal(err)
	}
	// The numbers and the list are sent as JSON, so a list reaches sqi as an
	// array, not as its JSON text in a string.
	if wantRaw := map[string]bool{"A": true, "B": true, "C": true, "E": true, "L": true}; !reflect.DeepEqual(raw, wantRaw) {
		t.Errorf("SubmittedParameters raw JSON = %#v, want %#v", raw, wantRaw)
	}
	want := map[string]string{
		"A": "1.0",
		"B": "0.00001",
		"C": "1e+20",
		"D": "007",
		"E": "5",
		"L": `[2,1.0e+20,"x"]`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SubmittedParameters = %#v, want %#v", got, want)
	}
}

// TestSubmittedParameters_NonJSONNumbersAreText pins that a top-level YAML
// number with no JSON spelling, a boolean or a null is submitted as its YAML
// text, not as a number.
func TestSubmittedParameters_NonJSONNumbersAreText(t *testing.T) {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte("X: 0x1F\nY: .inf\nZ: 1_000\nT: true\nN: null\n"), &node); err != nil {
		t.Fatal(err)
	}
	got, raw, err := conformance.SubmittedParameters(&node)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"X": "0x1F", "Y": ".inf", "Z": "1_000", "T": "true", "N": "null"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SubmittedParameters = %#v, want %#v", got, want)
	}
	if len(raw) != 0 {
		t.Errorf("SubmittedParameters raw JSON = %#v, want none", raw)
	}
}

func TestSubmittedParameters_ListItemNotJSONIsError(t *testing.T) {
	// yaml.v3 resolves each of these to !!int, !!float or !!bool, but none is
	// JSON: submitting the text would make sqi refuse the list for the
	// harness's reason, and an .invalid fixture would pass on it.
	for _, item := range []string{"0x1F", "0o17", "1_000", "+5", ".inf", ".nan", "True", "TRUE"} {
		t.Run(item, func(t *testing.T) {
			var node yaml.Node
			if err := yaml.Unmarshal([]byte("L: [1, "+item+"]\n"), &node); err != nil {
				t.Fatal(err)
			}
			if got, _, err := conformance.SubmittedParameters(&node); err == nil {
				t.Errorf("SubmittedParameters = %#v, want an error for list item %s", got, item)
			}
		})
	}
}

func TestLoadJobFixture_ExpectationsForOS(t *testing.T) {
	root, rel := writeFixture(t, "1.1--os.test.yaml", minimalTemplate+`expected:
  output:
  - COMMON
  - anyOf: [ALT1, ALT2]
  output_posix:
  - POSIX
  output_windows:
  - WINDOWS
  forbidden:
  - BAD
  forbidden_windows:
  - BADWIN
`)
	tests := []struct {
		goos          string
		wantOutput    []conformance.ExpectedLine
		wantForbidden []string
	}{
		{
			goos: "linux",
			wantOutput: []conformance.ExpectedLine{
				{Text: "COMMON"}, {AnyOf: []string{"ALT1", "ALT2"}}, {Text: "POSIX"},
			},
			wantForbidden: []string{"BAD"},
		},
		{
			goos: "windows",
			wantOutput: []conformance.ExpectedLine{
				{Text: "COMMON"}, {AnyOf: []string{"ALT1", "ALT2"}}, {Text: "WINDOWS"},
			},
			wantForbidden: []string{"BAD", "BADWIN"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.goos, func(t *testing.T) {
			fx, err := conformance.LoadJobFixture(root, rel, tt.goos)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fx.Output, tt.wantOutput) {
				t.Errorf("Output = %#v, want %#v", fx.Output, tt.wantOutput)
			}
			if !slices.Equal(fx.Forbidden, tt.wantForbidden) {
				t.Errorf("Forbidden = %q, want %q", fx.Forbidden, tt.wantForbidden)
			}
			if fx.Case.Path != rel || !fx.Case.IsJobTest {
				t.Errorf("Case = %+v, want a job test at %s", fx.Case, rel)
			}
		})
	}
}

func TestLoadJobFixture_UnknownExpectedKeyIsError(t *testing.T) {
	root, rel := writeFixture(t, "1.1--unknown.test.yaml", minimalTemplate+`expected:
  outputs:
  - X
`)
	_, err := conformance.LoadJobFixture(root, rel, "linux")
	if err == nil || !strings.Contains(err.Error(), "outputs") {
		t.Fatalf("err = %v, want an error naming the unknown key %q", err, "outputs")
	}
}

func TestJobFixture_NotApplicable(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		goos  string
		want  string
	}{
		{"environments", "environments:\n- specificationVersion: environment-2023-09\n", "linux", "standalone environment templates are not supported"},
		{"environments on windows", "environments:\n- specificationVersion: environment-2023-09\n", "windows", "standalone environment templates are not supported"},
		{"runOn windows on darwin", "runOn: [windows]\n", "darwin", "runOn excludes posix"},
		{"runOn windows on windows", "runOn: [windows]\n", "windows", ""},
		{"runOn posix on windows", "runOn: [posix]\n", "windows", "runOn excludes windows"},
		{"neither", "", "linux", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, rel := writeFixture(t, "1.1--na.test.yaml", minimalTemplate+tt.extra+"expected:\n  output: [x]\n")
			fx, err := conformance.LoadJobFixture(root, rel, tt.goos)
			if err != nil {
				t.Fatal(err)
			}
			if got := fx.NotApplicable(tt.goos); got != tt.want {
				t.Errorf("NotApplicable(%q) = %q, want %q", tt.goos, got, tt.want)
			}
			wantRunOn := strings.HasPrefix(tt.want, "runOn excludes")
			if got := fx.ExcludedByRunOn(tt.goos); got != wantRunOn {
				t.Errorf("ExcludedByRunOn(%q) = %v, want %v", tt.goos, got, wantRunOn)
			}
		})
	}
}

func TestLoadJobFixture_TaskFailureAndPathMapping(t *testing.T) {
	root, rel := writeFixture(t, "1.1--pm.test.yaml", minimalTemplate+`pathMapping:
- source_path_format: POSIX
  source_path: /mnt/src
  destination_path: /local/dst
- source_path_format: URI
  source_path: s3://bucket/a
  destination_path: /local/b
expected:
  taskFailure:
    exitCode: 42
`)
	fx, err := conformance.LoadJobFixture(root, rel, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if fx.TaskFailure == nil || fx.TaskFailure.ExitCode == nil || *fx.TaskFailure.ExitCode != 42 {
		t.Errorf("TaskFailure = %+v, want exit code 42", fx.TaskFailure)
	}
	want := []conformance.PathMappingRule{
		{SourcePathFormat: "POSIX", SourcePath: "/mnt/src", DestinationPath: "/local/dst"},
		{SourcePathFormat: "URI", SourcePath: "s3://bucket/a", DestinationPath: "/local/b"},
	}
	if !reflect.DeepEqual(fx.PathMapping, want) {
		t.Errorf("PathMapping = %+v, want %+v", fx.PathMapping, want)
	}
}

func TestLoadJobFixture_TemplateRoundTrip(t *testing.T) {
	body := minimalTemplate + `parameters:
  P: 1.0
expected:
  output: [x]
`
	root, rel := writeFixture(t, "1.1--rt.test.yaml", body)
	fx, err := conformance.LoadJobFixture(root, rel, "linux")
	if err != nil {
		t.Fatal(err)
	}
	var whole struct {
		Template any `yaml:"template"`
	}
	if err := yaml.Unmarshal([]byte(body), &whole); err != nil {
		t.Fatal(err)
	}
	var got any
	if err := yaml.Unmarshal([]byte(fx.Template), &got); err != nil {
		t.Fatalf("re-serialized template does not parse: %v\n%s", err, fx.Template)
	}
	if !reflect.DeepEqual(got, whole.Template) {
		t.Errorf("template round trip differs:\n got %#v\nwant %#v", got, whole.Template)
	}
	if fx.Parameters["P"] != "1.0" {
		t.Errorf("Parameters[P] = %q, want %q", fx.Parameters["P"], "1.0")
	}
}

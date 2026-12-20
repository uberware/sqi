// SPDX-License-Identifier: AGPL-3.0-or-later

package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// ExpectedLine is one entry of a job fixture's expected output: either a line
// that must appear (Text) or a set of alternatives of which one must (AnyOf).
// Exactly one of the two is set.
type ExpectedLine struct {
	Text  string
	AnyOf []string
}

// TaskFailure is a job fixture's expected.taskFailure: the run must fail, and
// when ExitCode is set the failing action must have exited with it.
type TaskFailure struct {
	ExitCode *int `yaml:"exitCode"`
}

// PathMappingRule is one entry of a job fixture's pathMapping, the rules the
// spec's runner hands to `openjd run` as a path-mapping file.
type PathMappingRule struct {
	SourcePathFormat string `yaml:"source_path_format"` // "POSIX", "WINDOWS" or "URI"
	SourcePath       string `yaml:"source_path"`
	DestinationPath  string `yaml:"destination_path"`
}

// JobFixture is one jobs/*.test.yaml fixture, decoded for one operating
// system: the expectations are those that apply on that OS.
type JobFixture struct {
	Case TestCase

	// Template is the fixture's job template, re-serialized from its YAML
	// node so scalar styles and quoting survive.
	Template string

	// Parameters are the fixture's job parameter values as a client submits
	// them; see [SubmittedParameters].
	Parameters map[string]string
	// RawJSONParameters names the Parameters a client submits as JSON
	// rather than as a string: the numbers and the lists. Each one's value
	// is its JSON text.
	RawJSONParameters map[string]bool

	// Output is expected.output followed by expected.output_<os>.
	Output []ExpectedLine
	// Forbidden is expected.forbidden followed by expected.forbidden_<os>.
	Forbidden []string
	// TaskFailure is expected.taskFailure, or nil.
	TaskFailure *TaskFailure

	// RunOn is the fixture's runOn list, or nil when it has none.
	RunOn []string
	// HasEnvironments reports a top-level environments: key (standalone
	// environment templates the runner passes with --env).
	HasEnvironments bool
	// PathMapping is the fixture's pathMapping rules.
	PathMapping []PathMappingRule
}

// NotApplicable reports why the fixture cannot be scored on goos, or "" when
// it can. The reason is derived from the fixture alone.
func (f JobFixture) NotApplicable(goos string) string {
	if f.HasEnvironments {
		return "standalone environment templates are not supported"
	}
	if f.ExcludedByRunOn(goos) {
		return "runOn excludes " + osKey(goos)
	}
	return ""
}

// ExcludedByRunOn reports whether the fixture's runOn list leaves out goos.
func (f JobFixture) ExcludedByRunOn(goos string) bool {
	return f.RunOn != nil && !slices.Contains(f.RunOn, osKey(goos))
}

// osKey is the spec runner's name for goos: "windows" on Windows, "posix"
// everywhere else. It selects output_<os>, forbidden_<os> and runOn entries.
func osKey(goos string) string {
	if goos == "windows" {
		return "windows"
	}
	return "posix"
}

// rawJobFixture is the on-disk shape of a fixture.
type rawJobFixture struct {
	Template     yaml.Node         `yaml:"template"`
	Parameters   yaml.Node         `yaml:"parameters"`
	Expected     yaml.Node         `yaml:"expected"`
	RunOn        []string          `yaml:"runOn"`
	Environments yaml.Node         `yaml:"environments"`
	PathMapping  []PathMappingRule `yaml:"pathMapping"`
}

// rawExpected is expected: as the spec's runner reads it.
type rawExpected struct {
	Output         []yaml.Node  `yaml:"output"`
	OutputPosix    []yaml.Node  `yaml:"output_posix"`
	OutputWindows  []yaml.Node  `yaml:"output_windows"`
	Forbidden      []string     `yaml:"forbidden"`
	ForbiddenPosix []string     `yaml:"forbidden_posix"`
	ForbiddenWin   []string     `yaml:"forbidden_windows"`
	TaskFailure    *TaskFailure `yaml:"taskFailure"`
}

// expectedKeys are the keys the spec's runner reads under expected:. Any other
// key is an error, so a key a newer runner adds cannot be silently ignored.
var expectedKeys = []string{
	"output", "output_posix", "output_windows",
	"forbidden", "forbidden_posix", "forbidden_windows",
	"taskFailure",
}

// LoadJobFixture reads the fixture at rel (relative to suiteRoot, slash
// separated) and decodes it for goos.
func LoadJobFixture(suiteRoot, rel, goos string) (JobFixture, error) {
	data, err := os.ReadFile(filepath.Join(suiteRoot, filepath.FromSlash(rel)))
	if err != nil {
		return JobFixture{}, err
	}
	var raw rawJobFixture
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return JobFixture{}, fmt.Errorf("%s: decode: %w", rel, err)
	}
	if raw.Template.Kind == 0 {
		return JobFixture{}, fmt.Errorf("%s: no template", rel)
	}
	tmpl, err := marshalNode(&raw.Template)
	if err != nil {
		return JobFixture{}, fmt.Errorf("%s: re-serialize template: %w", rel, err)
	}
	params, rawJSON, err := SubmittedParameters(&raw.Parameters)
	if err != nil {
		return JobFixture{}, fmt.Errorf("%s: parameters: %w", rel, err)
	}
	fx := JobFixture{
		Case:              ParseTestCase(rel),
		Template:          tmpl,
		Parameters:        params,
		RawJSONParameters: rawJSON,
		RunOn:             raw.RunOn,
		HasEnvironments:   raw.Environments.Kind != 0,
		PathMapping:       raw.PathMapping,
	}
	if err := decodeExpected(&raw.Expected, goos, &fx); err != nil {
		return JobFixture{}, fmt.Errorf("%s: expected: %w", rel, err)
	}
	return fx, nil
}

func decodeExpected(node *yaml.Node, goos string, fx *JobFixture) error {
	if node.Kind == 0 {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: want a mapping", node.Line)
	}
	for i := 0; i < len(node.Content); i += 2 {
		if k := node.Content[i].Value; !slices.Contains(expectedKeys, k) {
			return fmt.Errorf("line %d: unknown key %q", node.Content[i].Line, k)
		}
	}
	var exp rawExpected
	if err := node.Decode(&exp); err != nil {
		return err
	}
	osOutput, osForbidden := exp.OutputPosix, exp.ForbiddenPosix
	if osKey(goos) == "windows" {
		osOutput, osForbidden = exp.OutputWindows, exp.ForbiddenWin
	}
	for _, n := range slices.Concat(exp.Output, osOutput) {
		line, err := decodeExpectedLine(&n)
		if err != nil {
			return err
		}
		fx.Output = append(fx.Output, line)
	}
	fx.Forbidden = slices.Concat(exp.Forbidden, osForbidden)
	fx.TaskFailure = exp.TaskFailure
	return nil
}

func decodeExpectedLine(n *yaml.Node) (ExpectedLine, error) {
	switch n.Kind {
	case yaml.ScalarNode:
		return ExpectedLine{Text: n.Value}, nil
	case yaml.MappingNode:
		var m struct {
			AnyOf []string `yaml:"anyOf"`
		}
		if err := n.Decode(&m); err != nil {
			return ExpectedLine{}, err
		}
		if len(n.Content) != 2 || len(m.AnyOf) == 0 {
			return ExpectedLine{}, fmt.Errorf("line %d: an output mapping must be a non-empty anyOf alone", n.Line)
		}
		return ExpectedLine{AnyOf: m.AnyOf}, nil
	default:
		return ExpectedLine{}, fmt.Errorf("line %d: want a string or an anyOf mapping", n.Line)
	}
}

// SubmittedParameters writes a fixture's parameters: mapping the way a client
// submits job parameters: a scalar as its YAML text, a list as JSON. raw
// names the values a client submits as JSON rather than as a string: every
// list, and every YAML integer or float whose text is also a JSON number. Any
// other scalar (0x1F, .inf, a boolean) is submitted as text.
//
// The text is taken from the YAML node, never from a decoded Go value, so the
// value sqi receives is the one the fixture wrote: decoding 1.0 into an
// interface and printing it gives "1". A list's numbers keep their YAML text
// too, and its strings are JSON-quoted. A zero node yields an empty map.
func SubmittedParameters(node *yaml.Node) (values map[string]string, raw map[string]bool, err error) {
	values, raw = map[string]string{}, map[string]bool{}
	if node.Kind == yaml.DocumentNode && len(node.Content) == 1 {
		node = node.Content[0]
	}
	if node.Kind == 0 {
		return values, raw, nil
	}
	if node.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("line %d: want a mapping", node.Line)
	}
	for i := 0; i < len(node.Content); i += 2 {
		name, value := node.Content[i].Value, node.Content[i+1]
		switch value.Kind {
		case yaml.ScalarNode:
			values[name] = value.Value
			if isJSONNumber(value) {
				raw[name] = true
			}
		case yaml.SequenceNode:
			var b strings.Builder
			if err := writeJSON(&b, value); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", name, err)
			}
			values[name] = b.String()
			raw[name] = true
		default:
			return nil, nil, fmt.Errorf("%s: line %d: want a scalar or a list", name, value.Line)
		}
	}
	return values, raw, nil
}

// isJSONNumber reports whether n is a YAML integer or float whose text is also
// a JSON number.
func isJSONNumber(n *yaml.Node) bool {
	switch n.ShortTag() {
	case "!!int", "!!float":
		var num json.Number
		return json.Unmarshal([]byte(n.Value), &num) == nil
	}
	return false
}

// writeJSON writes n as JSON, keeping every number's YAML text.
func writeJSON(b *strings.Builder, n *yaml.Node) error {
	switch n.Kind {
	case yaml.SequenceNode:
		b.WriteByte('[')
		for i, item := range n.Content {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeJSON(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case yaml.ScalarNode:
		switch n.ShortTag() {
		case "!!int", "!!float", "!!bool":
			// YAML also reads 0x1F, 1_000, .inf and True as numbers and
			// booleans; JSON does not, and sqi would refuse the list for that.
			if !json.Valid([]byte(n.Value)) {
				return fmt.Errorf("line %d: list item %s has no JSON spelling", n.Line, n.Value)
			}
			b.WriteString(n.Value)
		case "!!null":
			b.WriteString("null")
		default:
			q, err := json.Marshal(n.Value)
			if err != nil {
				return err
			}
			b.Write(q)
		}
		return nil
	default:
		return fmt.Errorf("line %d: want a scalar or a list item", n.Line)
	}
}

func marshalNode(n *yaml.Node) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(n); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/uberware/sqi/internal/openjd/expr"
)

// Format identifies the wire format of a raw template submission.
type Format int

const (
	// FormatYAML means the raw bytes are YAML.
	FormatYAML Format = iota
	// FormatJSON means the raw bytes are JSON.
	FormatJSON
)

// Parse decodes raw YAML or JSON bytes into a [JobTemplate].
// It returns a low-level decode error for malformed documents; call
// [Validate] afterward to check semantic correctness.
func Parse(data []byte, f Format) (*JobTemplate, error) {
	var raw map[string]any
	if err := unmarshal(data, f, &raw); err != nil {
		return nil, f.wrapError(err)
	}
	return decodeJobTemplate(raw)
}

// ─── format helpers ──────────────────────────────────────────────────────────

func unmarshal(data []byte, f Format, dst any) error {
	switch f {
	case FormatYAML:
		return yaml.Unmarshal(data, dst)
	case FormatJSON:
		return json.Unmarshal(data, dst)
	default:
		return fmt.Errorf("openjd: unknown format %d", int(f))
	}
}

func (f Format) wrapError(err error) error {
	switch f {
	case FormatYAML:
		return fmt.Errorf("openjd: parse YAML: %w", err)
	default:
		return fmt.Errorf("openjd: parse JSON: %w", err)
	}
}

// ─── top-level decoder ───────────────────────────────────────────────────────

func decodeJobTemplate(raw map[string]any) (*JobTemplate, error) {
	t := &JobTemplate{}
	t.SpecificationVersion = getString(raw, "specificationVersion")
	t.Name = getString(raw, "name")
	t.Description = getString(raw, "description")
	t.Extensions = getStringSlice(raw, "extensions")
	_, t.ExtensionsSet = raw["extensions"]
	t.UnknownFields = unknownTopLevelFields(raw)
	t.unknownKeys = findUnknownKeys(raw)

	// RFC 0007's case-insensitive type names and its new parameter types are
	// an EXPR-extension feature, so every parameter decoder below needs to
	// know whether this template declares it. Extensions are decoded above
	// this point already -- naming the fact here is all that is required, no
	// reordering.
	exprDeclared := t.hasExtension("EXPR")

	pt, err := maybeDecodePathTranslation(raw)
	if err != nil {
		return nil, err
	}
	t.PathTranslation = pt

	// parameterDefinitions
	if defs, ok := raw["parameterDefinitions"]; ok {
		t.ParameterDefinitionsSet = true
		items, err := toSliceOfMaps(defs, "parameterDefinitions")
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			p, err := decodeJobParameter(item, exprDeclared)
			if err != nil {
				return nil, err
			}
			t.ParameterDefinitions = append(t.ParameterDefinitions, p)
		}
	}

	// jobEnvironments
	if envs, ok := raw["jobEnvironments"]; ok {
		items, err := toSliceOfMaps(envs, "jobEnvironments")
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			e, err := decodeEnvironment(item)
			if err != nil {
				return nil, err
			}
			t.JobEnvironments = append(t.JobEnvironments, e)
		}
	}

	// steps (required)
	if steps, ok := raw["steps"]; ok {
		items, err := toSliceOfMaps(steps, "steps")
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			s, err := decodeStepTemplate(item, exprDeclared)
			if err != nil {
				return nil, err
			}
			t.Steps = append(t.Steps, s)
		}
	}

	defaultEndOfLine(t)
	return t, nil
}

// defaultEndOfLine sets FEATURE_BUNDLE_1's endOfLine default, AUTO (Template
// Schemas §6.1), the host's own line endings, on every embedded file that
// gives none. Without the extension a file's data is written exactly as it
// appears, which an empty value tells the worker, so an explicit AUTO is
// cleared as well: a stored job is re-parsed for each assignment. Validation
// refuses the key without the extension.
func defaultEndOfLine(t *JobTemplate) {
	declared := t.hasExtension(ExtensionFeatureBundle1)
	forEachEmbeddedFile(t, func(f *EmbeddedFile, _ string) {
		switch {
		case declared && f.EndOfLine == "" && !f.endOfLineSet:
			f.EndOfLine = "AUTO"
		case !declared && f.EndOfLine == "AUTO":
			f.EndOfLine = ""
		}
	})
}

// unknownTopLevelFields returns the sorted top-level keys the schema does not
// define (templateKeySchema) and that do not name a supported extension, whose
// block a template that declares it may carry (e.g. SQI_PATH_TRANSLATION).
//
// The status check matches validateExtensions' two-part gate rather than bare
// registry presence. Presence alone would let a stray top-level key naming a
// registered but StatusInProgress extension through, even on a template that
// does not declare the extension, where an unregistered name is an error. A
// registry entry is a scoring and gating device, not a license to carry the
// name as a top-level field.
//
// A StepBlock extension (SQI_LOG_CHECKS) is never a legal top-level key: its
// block belongs on a step. It is returned here so validation rejects it, and
// reports it as a misplaced step block rather than as a generic unknown field.
func unknownTopLevelFields(raw map[string]any) []string {
	var out []string
	for k := range raw {
		if _, known := templateKeySchema.keys[k]; known {
			continue
		}
		if ext, isExt := LookupExtension(k); isExt && ext.Status == StatusSupported && !ext.StepBlock {
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// unknownStepFields returns the sorted keys of a step's raw mapping that the
// step template schema does not define (stepKeySchema). Step-block extensions
// (SQI_LOG_CHECKS, SQI_LOG_PROGRESS) are among them: validateUnknownStepFields
// accepts one when it is supported and declared.
func unknownStepFields(raw map[string]any) []string {
	var out []string
	for k := range raw {
		if _, known := stepKeySchema.keys[k]; !known {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ─── job parameter decoder ───────────────────────────────────────────────────

func decodeJobParameter(raw map[string]any, exprDeclared bool) (JobParameter, error) {
	p := JobParameter{
		Name:        getString(raw, "name"),
		Type:        canonicalJobParamType(getString(raw, "type"), exprDeclared),
		Description: getString(raw, "description"),
	}

	// default
	if err := decodeJobParamDefault(raw, &p, exprDeclared); err != nil {
		return p, err
	}

	// Constraint fields (allowedValues, minValue/maxValue, minLength/maxLength)
	// are decoded by a helper to keep this function's cyclomatic complexity
	// within bounds.
	if err := decodeJobParamConstraints(raw, &p); err != nil {
		return p, err
	}

	// objectType / dataFlow (PATH only; stored verbatim — validation enforces
	// the allowed values and the PATH-only constraint).
	if v, ok := raw["objectType"]; ok && v != nil {
		p.ObjectType = PathObjectType(anyToString(v))
	}
	if v, ok := raw["dataFlow"]; ok && v != nil {
		p.DataFlow = PathDataFlow(anyToString(v))
	}

	// userInterface (base-spec presentation hints)
	if v, ok := raw["userInterface"]; ok && v != nil {
		ui, err := decodeParameterUserInterface(v)
		if err != nil {
			return p, err
		}
		p.UserInterface = ui
	}

	return p, nil
}

// decodeJobParamDefault reads a parameter's default: a YAML sequence stored as
// canonical JSON for a list type (paramjson.go), and the strict scalar reader
// -- unchanged -- for every other type.
//
// exprDeclared is part of the condition, not redundant with the type check.
// Canonicalization leaves an unrecognized spelling verbatim, and "LIST[STRING]"
// written in a base-spec template is verbatim already equal to the
// JobParamTypeListString constant -- so a type-only dispatch would run the list
// reader for a template that never declared the extension, turning a parse
// error into a validation error. The template is rejected either way, but a
// base-spec template's behavior, diagnostics included, must not depend on
// EXPR support. TestListDefault_ListTypeWithoutEXPRStillRejected pins it.
func decodeJobParamDefault(raw map[string]any, p *JobParameter, exprDeclared bool) error {
	if exprDeclared && isListParamType(p.Type) {
		v, ok := raw["default"]
		if !ok || v == nil {
			return nil
		}
		s, err := encodeListDefault(v, p.Type)
		if err != nil {
			return err
		}
		p.Default = &s
		return nil
	}

	v, ok := raw["default"]
	if !ok || v == nil {
		return nil
	}
	read, want := scalarReader(p.Type)
	s, ok := read(v)
	if !ok {
		return fmt.Errorf("openjd: default must be %s", want)
	}
	p.Default = &s
	return nil
}

// decodeUIFileFilters populates ui's fileFilters and fileFilterDefault from
// the raw userInterface map m (PATH-only chooser-dialog metadata; validation
// enforces the PATH-only constraint). They are members of userInterface
// (Template Schemas §2.2), and anywhere else they are unknown keys.
func decodeUIFileFilters(m map[string]any, ui *ParameterUserInterface) error {
	if filters, ok := m["fileFilters"].([]any); ok {
		for i, v := range filters {
			f, err := decodePathFileFilter(v, fmt.Sprintf("parameterDefinition.userInterface.fileFilters[%d]", i))
			if err != nil {
				return err
			}
			ui.FileFilters = append(ui.FileFilters, f)
		}
	}
	if v, ok := m["fileFilterDefault"]; ok && v != nil {
		f, err := decodePathFileFilter(v, "parameterDefinition.userInterface.fileFilterDefault")
		if err != nil {
			return err
		}
		ui.FileFilterDefault = &f
	}
	return nil
}

// decodePathFileFilter decodes one <JobPathParameterFileFilter>.
func decodePathFileFilter(v any, ctx string) (PathFileFilter, error) {
	m, err := toMap(v, ctx)
	if err != nil {
		return PathFileFilter{}, err
	}
	f := PathFileFilter{Label: getString(m, "label")}
	if raw, ok := m["patterns"].([]any); ok {
		for _, p := range raw {
			f.Patterns = append(f.Patterns, anyToString(p))
		}
	}
	return f, nil
}

// decodeJobParamAllowedValues reads allowedValues. Presence is tracked
// separately from content: a declared list must hold at least one value, but
// omitting it entirely is legal. Each value is read as the parameter's type
// reads it (scalarReader), so a FLOAT number is written as its repr.
func decodeJobParamAllowedValues(raw map[string]any, p *JobParameter) error {
	v, ok := raw["allowedValues"]
	if !ok {
		return nil
	}
	p.AllowedValuesSet = true
	items, isList := toAnySlice(v)
	if !isList {
		return nil
	}
	read, want := scalarReader(p.Type)
	values, err := strictScalarSlice(items, "allowedValues", want, read)
	if err != nil {
		return err
	}
	p.AllowedValues = values
	return nil
}

// decodeJobParamConstraints populates the allowedValues, minValue/maxValue, and
// minLength/maxLength fields of p from the raw decoded map.
func decodeJobParamConstraints(raw map[string]any, p *JobParameter) error {
	if err := decodeJobParamAllowedValues(raw, p); err != nil {
		return err
	}

	// minValue / maxValue (INT, FLOAT) — left lenient: validate.go re-checks these
	// as numbers, so a non-scalar coercion cannot slip through. Strict scalar
	// decoding is reserved for fields with no such downstream type check.
	if v, ok := raw["minValue"]; ok && v != nil {
		s := anyToString(v)
		p.MinValue = &s
	}
	if v, ok := raw["maxValue"]; ok && v != nil {
		s := anyToString(v)
		p.MaxValue = &s
	}

	// minLength / maxLength (STRING, PATH)
	if n, ok, err := intFieldStrict(raw, "minLength", "minLength"); err != nil {
		return err
	} else if ok {
		p.MinLength = &n
	}
	if n, ok, err := intFieldStrict(raw, "maxLength", "maxLength"); err != nil {
		return err
	} else if ok {
		p.MaxLength = &n
	}

	// item: (LIST[*] element constraints). Decoded for every parameter, not
	// only a list-typed one: the EXPR gate lives on the TYPE, so a base-spec
	// template cannot declare a list type at all and its item: block is
	// unreachable from validation. Gating here too would add a conditional
	// with nothing behind it.
	if v, ok := raw["item"]; ok && v != nil {
		it, err := decodeItemConstraint(v, "item", listElemType(p.Type), 0)
		if err != nil {
			return err
		}
		p.Item = it
	}

	return nil
}

// maxItemDepth is how many nested item: levels are meaningful. RFC 0007 allows
// list[list[T]] and no deeper, so exactly two ItemConstraint levels can ever
// apply to anything: the outer list's elements, and the inner list's.
const maxItemDepth = 1

// decodeItemConstraint decodes one level of a LIST[*] item: block.
//
// depth is the current nesting level. A block nested deeper than maxItemDepth
// describes a list that cannot exist, so it is an error rather than a silently
// ignored key: a constraint nothing ever applies is worse than no constraint,
// because the template author believes it is in force.
func decodeItemConstraint(v any, field string, elem JobParamType, depth int) (*ItemConstraint, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("openjd: %s must be a mapping", field)
	}

	it := &ItemConstraint{}
	if err := decodeItemValueConstraints(m, field, elem, it); err != nil {
		return nil, err
	}
	if err := decodeItemLengthConstraints(m, field, it); err != nil {
		return nil, err
	}
	if err := decodeNestedItemConstraint(m, field, elem, depth, it); err != nil {
		return nil, err
	}
	return it, nil
}

// decodeItemValueConstraints reads the value-shaped keys of an item: block --
// allowedValues, minValue, maxValue. Each scalar is stored as written and
// type-checked later against the element type elem; an allowedValues element
// that is a mapping or list is refused here, and each one is read as elem reads
// it (scalarReader), so a LIST[FLOAT] item's number is written as its repr.
// field names the block for error messages.
func decodeItemValueConstraints(m map[string]any, field string, elem JobParamType, it *ItemConstraint) error {
	if av, ok := m["allowedValues"]; ok {
		it.AllowedValuesSet = true
		if items, isList := toAnySlice(av); isList {
			read, want := scalarReader(elem)
			values, err := strictScalarSlice(items, field+".allowedValues", want, read)
			if err != nil {
				return err
			}
			it.AllowedValues = values
		}
	}
	if mv, ok := m["minValue"]; ok && mv != nil {
		s := anyToString(mv)
		it.MinValue = &s
	}
	if mv, ok := m["maxValue"]; ok && mv != nil {
		s := anyToString(mv)
		it.MaxValue = &s
	}
	return nil
}

// decodeItemLengthConstraints reads minLength and maxLength, which -- unlike
// the value keys -- must be integers at decode time and so can fail.
func decodeItemLengthConstraints(m map[string]any, field string, it *ItemConstraint) error {
	if n, ok, err := intFieldStrict(m, "minLength", field+".minLength"); err != nil {
		return err
	} else if ok {
		it.MinLength = &n
	}
	if n, ok, err := intFieldStrict(m, "maxLength", field+".maxLength"); err != nil {
		return err
	} else if ok {
		it.MaxLength = &n
	}
	return nil
}

// decodeNestedItemConstraint reads an inner item: block, enforcing the depth
// cap that keeps a constraint from describing a list the type system cannot
// express.
func decodeNestedItemConstraint(m map[string]any, field string, elem JobParamType, depth int, it *ItemConstraint) error {
	inner, ok := m["item"]
	if !ok || inner == nil {
		return nil
	}
	if depth >= maxItemDepth {
		return fmt.Errorf("openjd: %s.item nests deeper than list[list[T]] allows", field)
	}
	nested, err := decodeItemConstraint(inner, field+".item", listElemType(elem), depth+1)
	if err != nil {
		return err
	}
	it.Item = nested
	return nil
}

// decodeParameterUserInterface decodes the optional userInterface hint object on
// a job parameter. Unknown control values are accepted here and rejected during
// validation, mirroring how parse stays lenient and validate enforces.
func decodeParameterUserInterface(v any) (*ParameterUserInterface, error) {
	m, err := toMap(v, "parameterDefinition.userInterface")
	if err != nil {
		return nil, err
	}
	_, labelSet := m["label"]
	_, groupLabelSet := m["groupLabel"]
	ui := &ParameterUserInterface{
		Control:       ControlType(getString(m, "control")),
		Label:         getString(m, "label"),
		GroupLabel:    getString(m, "groupLabel"),
		LabelSet:      labelSet,
		GroupLabelSet: groupLabelSet,
	}
	if n, ok, err := intFieldStrict(m, "decimals", "userInterface.decimals"); err != nil {
		return nil, err
	} else if ok {
		ui.Decimals = &n
	}
	if v, ok := m["singleStepDelta"]; ok && v != nil {
		s := anyToString(v)
		ui.SingleStepDelta = &s
	}
	if err := decodeUIFileFilters(m, ui); err != nil {
		return nil, err
	}
	return ui, nil
}

// ─── environment decoder ─────────────────────────────────────────────────────

func decodeEnvironment(raw map[string]any) (Environment, error) {
	e := Environment{
		Name:        getString(raw, "name"),
		Description: getString(raw, "description"),
	}

	// variables
	if v, ok := raw["variables"]; ok && v != nil {
		vars, err := decodeEnvVars(v, e.Name)
		if err != nil {
			return e, err
		}
		e.Variables = vars
	}

	// script
	if s, ok := raw["script"]; ok && s != nil {
		sm, err := toMap(s, "environment.script")
		if err != nil {
			return e, err
		}
		script, err := decodeEnvironmentScript(sm)
		if err != nil {
			return e, err
		}
		e.Script = &script
	}

	return e, nil
}

// decodeEnvVars decodes an environment's variables mapping, rejecting a
// non-scalar value rather than stringifying it into a "map[...]" environment
// value that the worker would export into the running task's session. envName
// labels the owning environment in error messages.
func decodeEnvVars(v any, envName string) (map[string]string, error) {
	m, ok := toMapOK(v) // normalizes yaml.v3 map[any]any to map[string]any
	if !ok {
		return nil, fmt.Errorf("openjd: environment %q variables must be a mapping", envName)
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		s, ok := scalarToString(val)
		if !ok {
			return nil, fmt.Errorf(
				"openjd: environment %q variable %q must be %s", envName, k, wantString,
			)
		}
		out[k] = s
	}
	return out, nil
}

func decodeEnvironmentScript(raw map[string]any) (EnvironmentScript, error) {
	s := EnvironmentScript{}

	if ef, ok := raw["embeddedFiles"]; ok {
		s.EmbeddedFilesSet = true
		if ef == nil {
			ef = []any{}
		}
		files, err := decodeEmbeddedFiles(ef)
		if err != nil {
			return s, err
		}
		s.EmbeddedFiles = files
	}

	if v, ok := raw["let"]; ok {
		s.LetSet = true
		if v == nil {
			v = []any{}
		}
		lets, err := strictStringSlice(v, "let", wantString)
		if err != nil {
			return s, err
		}
		s.Let = lets
	}

	// actions (required)
	if a, ok := raw["actions"]; ok && a != nil {
		am, err := toMap(a, "environment.script.actions")
		if err != nil {
			return s, err
		}
		actions, err := decodeEnvironmentActions(am)
		if err != nil {
			return s, err
		}
		s.Actions = actions
	}

	return s, nil
}

func decodeEnvironmentActions(raw map[string]any) (EnvironmentActions, error) {
	a := EnvironmentActions{}
	if v, ok := raw["onEnter"]; ok && v != nil {
		m, err := toMap(v, "onEnter")
		if err != nil {
			return a, err
		}
		action, err := decodeAction(m)
		if err != nil {
			return a, err
		}
		a.OnEnter = &action
	}
	if v, ok := raw["onExit"]; ok && v != nil {
		m, err := toMap(v, "onExit")
		if err != nil {
			return a, err
		}
		action, err := decodeAction(m)
		if err != nil {
			return a, err
		}
		a.OnExit = &action
	}
	return a, nil
}

// ─── step template decoder ───────────────────────────────────────────────────

// decodeStepTemplateScript decodes a step's optional script: key, returning
// (nil, nil) when the key is absent or null.
func decodeStepTemplateScript(raw map[string]any) (*StepScript, error) {
	v, ok := raw["script"]
	if !ok || v == nil {
		return nil, nil
	}
	m, err := toMap(v, "step.script")
	if err != nil {
		return nil, err
	}
	script, err := decodeStepScript(m)
	if err != nil {
		return nil, err
	}
	return &script, nil
}

// decodeStepScriptOrSimpleAction decodes a step's script and, when the step
// gives a FEATURE_BUNDLE_1 SimpleAction instead, the script it expands into.
func decodeStepScriptOrSimpleAction(raw map[string]any, s *StepTemplate) error {
	script, err := decodeStepTemplateScript(raw)
	if err != nil {
		return err
	}
	s.Script = script
	_, s.scriptSet = raw["script"]
	return decodeSimpleActions(raw, s)
}

func decodeStepTemplate(raw map[string]any, exprDeclared bool) (StepTemplate, error) {
	s := StepTemplate{
		Name:        getString(raw, "name"),
		Description: getString(raw, "description"),
	}

	// script, or a FEATURE_BUNDLE_1 SimpleAction expanded into one
	if err := decodeStepScriptOrSimpleAction(raw, &s); err != nil {
		return s, err
	}

	// stepEnvironments
	envs, envsSet, err := decodeStepEnvironmentList(raw)
	s.StepEnvironmentsSet = envsSet
	if err != nil {
		return s, err
	}
	s.StepEnvironments = envs

	// parameterSpace
	if v, ok := raw["parameterSpace"]; ok && v != nil {
		m, err := toMap(v, "parameterSpace")
		if err != nil {
			return s, err
		}
		ps, err := decodeStepParameterSpace(m, exprDeclared)
		if err != nil {
			return s, err
		}
		s.ParameterSpace = &ps
	}

	// hostRequirements
	if v, ok := raw["hostRequirements"]; ok && v != nil {
		m, err := toMap(v, "hostRequirements")
		if err != nil {
			return s, err
		}
		hr, err := decodeHostRequirements(m)
		if err != nil {
			return s, err
		}
		s.HostRequirements = &hr
	}

	// dependencies
	deps, depsSet, err := decodeStepDependencyList(raw)
	s.DependenciesSet = depsSet
	if err != nil {
		return s, err
	}
	s.Dependencies = deps

	// let
	lets, letSet, err := decodeStepLet(raw)
	s.LetSet = letSet
	if err != nil {
		return s, err
	}
	s.Let = lets

	// Every key the step schema does not define is recorded so validation can
	// reject it (or, for a declared step-block extension, accept it); the
	// decoder otherwise drops step keys it does not know.
	s.UnknownFields = unknownStepFields(raw)
	if v, ok := raw[ExtensionLogChecks]; ok {
		s.LogChecks = decodeLogChecks(v)
	}
	if v, ok := raw[ExtensionLogProgress]; ok {
		s.LogProgress = decodeLogProgress(v)
	}

	return s, nil
}

// decodeStepLet returns a step's let: block, following the same
// (value, present, error) shape as [decodeStepDependencyList] and
// [decodeStepEnvironmentList]: absent yields (nil, false, nil), present-but-
// empty yields (nil, true, nil), so a declared but empty list is
// distinguishable from an omitted one.
func decodeStepLet(raw map[string]any) (lets []string, set bool, err error) {
	v, ok := raw["let"]
	if !ok {
		return nil, false, nil
	}
	if v == nil {
		return nil, true, nil
	}
	lets, err = strictStringSlice(v, "let", wantString)
	if err != nil {
		return nil, true, err
	}
	return lets, true, nil
}

func decodeStepEnvironmentList(raw map[string]any) ([]Environment, bool, error) {
	v, ok := raw["stepEnvironments"]
	if !ok {
		return nil, false, nil
	}
	if v == nil {
		return nil, true, nil
	}
	items, err := toSliceOfMaps(v, "stepEnvironments")
	if err != nil {
		return nil, true, err
	}
	envs := make([]Environment, 0, len(items))
	for _, item := range items {
		e, err := decodeEnvironment(item)
		if err != nil {
			return nil, true, err
		}
		envs = append(envs, e)
	}
	return envs, true, nil
}

func decodeStepDependencyList(raw map[string]any) ([]StepDependency, bool, error) {
	v, ok := raw["dependencies"]
	if !ok {
		return nil, false, nil
	}
	if v == nil {
		return nil, true, nil
	}
	items, err := toSliceOfMaps(v, "dependencies")
	if err != nil {
		return nil, true, err
	}
	deps := make([]StepDependency, 0, len(items))
	for _, item := range items {
		deps = append(deps, StepDependency{DependsOn: getString(item, "dependsOn")})
	}
	return deps, true, nil
}

func decodeStepScript(raw map[string]any) (StepScript, error) {
	s := StepScript{}

	if v, ok := raw["embeddedFiles"]; ok {
		s.EmbeddedFilesSet = true
		if v == nil {
			v = []any{}
		}
		files, err := decodeEmbeddedFiles(v)
		if err != nil {
			return s, err
		}
		s.EmbeddedFiles = files
	}

	if v, ok := raw["let"]; ok {
		s.LetSet = true
		if v == nil {
			v = []any{}
		}
		lets, err := strictStringSlice(v, "let", wantString)
		if err != nil {
			return s, err
		}
		s.Let = lets
	}

	// actions (required)
	if v, ok := raw["actions"]; ok && v != nil {
		m, err := toMap(v, "step.script.actions")
		if err != nil {
			return s, err
		}
		actions, err := decodeStepActions(m)
		if err != nil {
			return s, err
		}
		s.Actions = actions
	}

	return s, nil
}

func decodeStepActions(raw map[string]any) (StepActions, error) {
	a := StepActions{}
	if v, ok := raw["onRun"]; ok && v != nil {
		m, err := toMap(v, "onRun")
		if err != nil {
			return a, err
		}
		act, err := decodeAction(m)
		if err != nil {
			return a, err
		}
		a.OnRun = act
	}
	return a, nil
}

// ─── host requirements decoder ───────────────────────────────────────────────

func decodeHostRequirements(raw map[string]any) (HostRequirements, error) {
	hr := HostRequirements{}

	if v, ok := raw["amounts"]; ok && v != nil {
		items, err := toSliceOfMaps(v, "hostRequirements.amounts")
		if err != nil {
			return hr, err
		}
		for i, item := range items {
			a := AmountRequirement{Name: getString(item, "name")}
			field := fmt.Sprintf("hostRequirements.amounts[%d]", i)
			var err error
			if a.Min, err = decodeAmountBound(item, "min", field+".min"); err != nil {
				return hr, err
			}
			if a.Max, err = decodeAmountBound(item, "max", field+".max"); err != nil {
				return hr, err
			}
			hr.Amounts = append(hr.Amounts, a)
		}
	}

	if v, ok := raw["attributes"]; ok && v != nil {
		items, err := toSliceOfMaps(v, "hostRequirements.attributes")
		if err != nil {
			return hr, err
		}
		for i, item := range items {
			a := AttributeRequirement{Name: getString(item, "name")}
			field := fmt.Sprintf("hostRequirements.attributes[%d]", i)
			var err error
			if a.AnyOf, err = getStringSliceStrict(item, "anyOf", field+".anyOf", wantString); err != nil {
				return hr, err
			}
			if a.AllOf, err = getStringSliceStrict(item, "allOf", field+".allOf", wantString); err != nil {
				return hr, err
			}
			hr.Attributes = append(hr.Attributes, a)
		}
	}

	return hr, nil
}

// ─── parameter space decoder ─────────────────────────────────────────────────

func decodeStepParameterSpace(raw map[string]any, exprDeclared bool) (StepParameterSpace, error) {
	ps := StepParameterSpace{}

	if v, ok := raw["combination"]; ok && v != nil {
		s := anyToString(v)
		ps.Combination = &s
	}

	if v, ok := raw["taskParameterDefinitions"]; ok && v != nil {
		items, err := toSliceOfMaps(v, "taskParameterDefinitions")
		if err != nil {
			return ps, err
		}
		for _, item := range items {
			tp, err := decodeTaskParamDefinition(item, exprDeclared)
			if err != nil {
				return ps, err
			}
			ps.TaskParameterDefinitions = append(ps.TaskParameterDefinitions, tp)
		}
	}

	return ps, nil
}

func decodeTaskParamDefinition(raw map[string]any, exprDeclared bool) (TaskParamDefinition, error) {
	tp := TaskParamDefinition{
		Name: getString(raw, "name"),
		Type: canonicalTaskParamType(getString(raw, "type"), exprDeclared),
	}

	// range field — either a string expression (INT) or a list of values
	if v, ok := raw["range"]; ok && v != nil {
		switch rv := v.(type) {
		case string:
			tp.RangeExpr = &rv
		default:
			read := scalarToString
			if tp.Type == TaskParamTypeFloat {
				read = floatScalarText
			}
			list, err := strictScalarSlice(v, "range", wantStringOrNumber, read)
			if err != nil {
				return tp, err
			}
			tp.RangeList = list
		}
	}

	// chunks (CHUNK[INT] only)
	if v, ok := raw["chunks"]; ok && v != nil {
		chunks, err := decodeTaskChunks(v)
		if err != nil {
			return tp, err
		}
		tp.Chunks = chunks
	}

	return tp, nil
}

// decodeTaskChunks decodes a CHUNK[INT] parameter's chunks block, rejecting a
// non-integer defaultTaskCount or targetRuntimeSeconds (one that is neither an
// integer nor a format string) rather than silently coercing it to 0.
func decodeTaskChunks(v any) (*TaskChunks, error) {
	m, err := toMap(v, "chunks")
	if err != nil {
		return nil, err
	}
	// rangeConstraint is not defaulted here: the spec marks it required (no
	// @optional annotation, unlike targetRuntimeSeconds on the line above it in
	// the schema). Defaulting it would make a missing value invisible to
	// validation.
	var chunks TaskChunks
	n, ex, ok, err := chunkIntField(m, "defaultTaskCount")
	if err != nil {
		return nil, err
	}
	if ok {
		chunks.DefaultTaskCount, chunks.DefaultTaskCountExpr = n, ex
	}
	n, ex, ok, err = chunkIntField(m, "targetRuntimeSeconds")
	if err != nil {
		return nil, err
	}
	if ok {
		if ex != nil {
			chunks.TargetRuntimeSecondsExpr = ex
		} else {
			chunks.TargetRuntimeSeconds = &n
		}
	}
	if rc, ok := m["rangeConstraint"]; ok && rc != nil {
		chunks.RangeConstraint = anyToString(rc)
	}
	return &chunks, nil
}

// chunkIntField decodes one of a chunks block's two sizing fields, both typed
// `<integer> | <intstring> # @fmtstring`. An integer, or a string holding one,
// decodes to n. A string carrying a format-string reference is returned as
// expr, to be resolved against job parameters at submission. Anything else
// -- "ten", a mapping, a sequence -- is rejected rather than coerced to 0.
func chunkIntField(m map[string]any, key string) (n int, format *string, present bool, err error) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, nil, false, nil
	}
	if i, ok := scalarToInt(v); ok {
		return i, nil, true, nil
	}
	if s, ok := v.(string); ok && strings.Contains(s, "{{") {
		return 0, &s, true, nil
	}
	return 0, nil, false, fmt.Errorf("openjd: chunks.%s must be an integer or a format string", key)
}

// ─── embedded file decoder ───────────────────────────────────────────────────

// decodeEmbeddedFiles decodes an embeddedFiles sequence (shared by step and
// environment scripts).
func decodeEmbeddedFiles(v any) ([]EmbeddedFile, error) {
	items, err := toSliceOfMaps(v, "embeddedFiles")
	if err != nil {
		return nil, err
	}
	out := make([]EmbeddedFile, 0, len(items))
	for i, item := range items {
		ef, err := decodeEmbeddedFile(item, i)
		if err != nil {
			return nil, err
		}
		out = append(out, ef)
	}
	return out, nil
}

func decodeEmbeddedFile(raw map[string]any, idx int) (EmbeddedFile, error) {
	// data is the file's content, which becomes the script the task executes;
	// reject a non-scalar rather than coercing it to a "map[...]" body.
	data, _, err := scalarFieldStrict(raw, "data", fmt.Sprintf("embeddedFiles[%d].data", idx), wantString)
	if err != nil {
		return EmbeddedFile{}, err
	}
	ef := EmbeddedFile{
		Name:        getString(raw, "name"),
		Filename:    getString(raw, "filename"),
		FilenameSet: func() bool { _, ok := raw["filename"]; return ok }(),
		Data:        data,
		Type:        EmbeddedFileType(getString(raw, "type")),
		EndOfLine:   getString(raw, "endOfLine"),
	}
	_, ef.endOfLineSet = raw["endOfLine"]
	if v, ok := raw["runnable"]; ok {
		if b, ok := v.(bool); ok {
			ef.Runnable = b
		}
	}
	return ef, nil
}

// ─── action decoder ───────────────────────────────────────────────────────────

func decodeAction(raw map[string]any) (Action, error) {
	a := Action{
		Command: getString(raw, "command"),
	}

	if v, ok := raw["args"]; ok {
		a.ArgsSet = true
		if v == nil {
			v = []any{}
		}
		args, err := strictStringSlice(v, "args", wantString)
		if err != nil {
			return a, err
		}
		a.Args = args
	}

	if n, format, ok, err := posIntField(raw, "timeout"); err != nil {
		return a, err
	} else if ok {
		a.TimeoutSeconds, a.TimeoutExpr = n, format
		a.TimeoutSet = true
	}

	if v, ok := raw["cancelation"]; ok && v != nil {
		m, err := toMap(v, "cancelation")
		if err != nil {
			return a, err
		}
		if a.Cancelation, err = decodeCancelation(m); err != nil {
			return a, err
		}
	}

	return a, nil
}

// decodeCancelation decodes an action's cancelation mapping. Its mode and
// notifyPeriodInSeconds may be FEATURE_BUNDLE_1 format strings, kept as text.
func decodeCancelation(m map[string]any) (*CancelationMethod, error) {
	cm := &CancelationMethod{}
	if mode := getString(m, "mode"); isFormatString(mode) {
		cm.ModeExpr = &mode
	} else {
		cm.Mode = CancelationMode(mode)
	}
	n, format, ok, err := posIntField(m, "notifyPeriodInSeconds")
	if err != nil {
		return nil, err
	}
	if ok {
		cm.NotifyPeriodSeconds, cm.NotifyPeriodExpr = n, format
		cm.NotifyPeriodSet = true
	}
	return cm, nil
}

// ─── low-level helpers ────────────────────────────────────────────────────────

// getString returns the string value for key in m, or "" if absent/not a string.
func getString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", v)
}

// getStringSlice returns a []string for key in m, or nil.
func getStringSlice(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	items, _ := toAnySlice(v)
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, anyToString(item))
	}
	return out
}

// intFieldStrict reads an integer field key from m, returning (value, present,
// error). An absent or nil value yields (0, false, nil). A present value that is
// not an integer (a mapping, sequence, boolean, fractional number, or
// non-numeric string) is an error rather than a silent coercion to 0 — these
// fields are typed integers carrying no template references, so a non-integer is
// malformed. field names the document path for error messages.
func intFieldStrict(m map[string]any, key, field string) (value int, present bool, err error) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false, nil
	}
	n, ok := scalarToInt(v)
	if !ok {
		return 0, false, fmt.Errorf("openjd: %s must be an integer", field)
	}
	return n, true, nil
}

// posIntField reads a <posinteger> | <posintstring> field: an integer, a
// string holding one (white space around it ignored, Template Schemas §7.5),
// or a format string (FEATURE_BUNDLE_1), whose text is returned in format
// with value 0. Validation decides whether a format string is allowed; any
// other value is an error. An absent or nil value yields present false.
func posIntField(m map[string]any, key string) (value int, format *string, present bool, err error) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, nil, false, nil
	}
	if s, ok := v.(string); ok {
		if isFormatString(s) {
			return 0, &s, true, nil
		}
		v = expr.TrimNumericSpace(s)
	}
	n, ok := scalarToInt(v)
	if !ok {
		return 0, nil, false, fmt.Errorf("openjd: %s must be an integer, or with FEATURE_BUNDLE_1 a format string", key)
	}
	return n, nil, true, nil
}

// scalarToInt converts a scalar integer value (int, int64, an integral float, or
// a base-10 integer string) to an int, reporting ok=false for any other value:
// a mapping, sequence, boolean, fractional number, or non-numeric string.
func scalarToInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case string:
		if i, err := strconv.Atoi(n); err == nil {
			return i, true
		}
		return 0, false
	default:
		return 0, false
	}
}

// decodeAmountBound reads a scalar min/max bound from item[key], rejecting a
// non-scalar value (a nested mapping or sequence) instead of stringifying it
// via fmt. A coerced bound like "map[nested:1]" is stored verbatim and — for a
// non-reserved capability name — never numerically validated, silently
// corrupting the reservation. field names the document path for error messages.
// Absent or nil values yield (nil, nil); a numeric or template-reference string
// bound is returned as-is.
func decodeAmountBound(item map[string]any, key, field string) (*string, error) {
	s, ok, err := scalarFieldStrict(item, key, field, wantStringOrNumber)
	if err != nil || !ok {
		return nil, err
	}
	return &s, nil
}

// scalarFieldStrict reads a scalar field key from m, rejecting a non-scalar
// value (a mapping or sequence) instead of stringifying it via fmt.
// Such a coerced value (e.g. a "map[...]" default, env value, or embedded-file
// data) would otherwise be substituted verbatim into a running task's command,
// script, or environment. Absent or nil values yield ("", false, nil); a scalar
// is returned in string form. field names the document path for error messages,
// and want what the field accepts (wantString and its siblings).
func scalarFieldStrict(m map[string]any, key, field, want string) (value string, present bool, err error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", false, nil
	}
	s, ok := scalarToString(v)
	if !ok {
		return "", false, fmt.Errorf("openjd: %s must be %s", field, want)
	}
	return s, true, nil
}

// What a scalar field accepts, as a decoder error names it when the field
// holds a mapping or list instead. A number or boolean in a string field is
// refused by the key walk (fieldvalues.go), which knows every field's pointer,
// so a decoder that reads one only names the kinds it can read.
const (
	wantString         = "a string"
	wantStringOrNumber = "a string or a number"
	wantScalar         = "a string, number, or boolean"
)

// getStringSliceStrict returns a []string for key in m, rejecting a non-scalar
// element instead of stringifying it. Absent or nil values yield (nil, nil).
func getStringSliceStrict(m map[string]any, key, field, want string) ([]string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return nil, nil
	}
	return strictStringSlice(v, field, want)
}

// strictStringSlice converts a sequence value into a []string, rejecting a
// non-scalar element rather than coercing it via fmt — a silent coercion that
// turns e.g. anyOf: [{min: 1}] into the meaningless value "map[min:1]". A value
// that is not a sequence is itself an error. field names the document path,
// and want what each element accepts (wantString and its siblings).
func strictStringSlice(v any, field, want string) ([]string, error) {
	return strictScalarSlice(v, field, want, scalarToString)
}

// strictScalarSlice is strictStringSlice reading each element with read,
// which reports ok=false for an element it refuses.
func strictScalarSlice(v any, field, want string, read func(any) (string, bool)) ([]string, error) {
	items, ok := toAnySlice(v)
	if !ok {
		return nil, fmt.Errorf("openjd: %s must be a sequence", field)
	}
	out := make([]string, 0, len(items))
	for i, item := range items {
		s, ok := read(item)
		if !ok {
			return nil, fmt.Errorf("openjd: %s[%d] must be %s", field, i, want)
		}
		out = append(out, s)
	}
	return out, nil
}

// scalarToString converts a scalar value (string, integer, float, or boolean)
// to its string form, reporting ok=false for any other type (mapping,
// sequence, or nil).
func scalarToString(v any) (string, bool) {
	switch s := v.(type) {
	case string:
		return s, true
	case int:
		return strconv.Itoa(s), true
	case int64:
		return strconv.FormatInt(s, 10), true
	case uint64:
		return strconv.FormatUint(s, 10), true
	case float64:
		return strconv.FormatFloat(s, 'g', -1, 64), true
	case bool:
		if s {
			return "true", true
		}
		return "false", true
	default:
		return "", false
	}
}

// scalarReader gives how a scalar value of parameter type t is read, and what
// a decoder error names when the value is a mapping or list instead. A type
// the decoder does not recognize reads any scalar, for validation to judge.
func scalarReader(t JobParamType) (read func(any) (string, bool), want string) {
	switch t {
	case JobParamTypeFloat:
		return floatScalarText, wantStringOrNumber
	case JobParamTypeInt:
		return scalarToString, wantStringOrNumber
	case JobParamTypeString, JobParamTypePath, JobParamTypeRangeExpr:
		return scalarToString, wantString
	}
	return scalarToString, wantScalar
}

// floatScalarText is scalarToString for a FLOAT value. A value given as a
// number has no text of its own, so it is written as Python's repr(float)
// writes it (Template Schemas §2.4 as revised by openjd-specifications#214):
// `default: 2` is "2.0" and 1e20 is "1e+20". A string keeps its text, and any
// other scalar, an infinite or NaN number included, is read as scalarToString
// reads it, for validation to refuse.
func floatScalarText(v any) (string, bool) {
	switch n := v.(type) {
	case int:
		return expr.FormatFloat(float64(n)), true
	case int64:
		return expr.FormatFloat(float64(n)), true
	case uint64:
		return expr.FormatFloat(float64(n)), true
	case float64:
		if !math.IsInf(n, 0) && !math.IsNaN(n) {
			return expr.FormatFloat(n), true
		}
	}
	return scalarToString(v)
}

// toSliceOfMaps converts v to []map[string]any, returning an error
// if v is not a slice or any element is not a map.
func toSliceOfMaps(v any, field string) ([]map[string]any, error) {
	items, ok := toAnySlice(v)
	if !ok {
		return nil, fmt.Errorf("openjd: %s must be a sequence", field)
	}
	out := make([]map[string]any, 0, len(items))
	for i, item := range items {
		m, ok := toMapOK(item)
		if !ok {
			return nil, fmt.Errorf("openjd: %s[%d] must be a mapping", field, i)
		}
		out = append(out, m)
	}
	return out, nil
}

// toMap converts v to map[string]any, returning an error on failure.
func toMap(v any, field string) (map[string]any, error) {
	m, ok := toMapOK(v)
	if !ok {
		return nil, fmt.Errorf("openjd: %s must be a mapping", field)
	}
	return m, nil
}

// toMapOK converts v to map[string]any without allocating an error.
func toMapOK(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case map[any]any:
		// yaml.v3 can return this for non-string keys; normalize it.
		out := make(map[string]any, len(m))
		for k, val := range m {
			out[fmt.Sprintf("%v", k)] = val
		}
		return out, true
	default:
		return nil, false
	}
}

// toAnySlice coerces v into a []interface{}.
func toAnySlice(v any) ([]any, bool) {
	switch s := v.(type) {
	case []any:
		return s, true
	default:
		return nil, false
	}
}

// anyToString converts an arbitrary value to its string representation. It is
// the lenient counterpart of [scalarToString]: scalars are formatted the same
// way, but a mapping or sequence falls back to fmt rather than being rejected.
func anyToString(v any) string {
	if s, ok := scalarToString(v); ok {
		return s
	}
	if v == nil {
		return ""
	}
	return fmt.Sprintf("%v", v)
}

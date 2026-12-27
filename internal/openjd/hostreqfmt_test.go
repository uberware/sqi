// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/openjd"
	"github.com/uberware/sqi/internal/store"
	"github.com/uberware/sqi/internal/store/fake"
)

// Template Schemas §3.3: an amount's or attribute's name is a format string,
// subject to the capability-name constraints after it is resolved, and no two
// amounts (or attributes) may share a name after resolution. Every
// host-requirement format string is resolved at Job creation, against the
// bound job parameters.

func hostReqTemplate(ext, hostReqs string) string {
	return fmt.Sprintf(`
specificationVersion: jobtemplate-2023-09
%s
name: HostReqFormatStrings
parameterDefinitions:
  - {name: AmountName, type: STRING, default: amount.custom}
  - {name: AttrName, type: STRING, default: attr.custom}
  - {name: Min, type: INT, default: 2}
  - {name: Value, type: STRING, default: blue}
steps:
  - name: Step1
    hostRequirements:
%s
    script:
      actions:
        onRun:
          command: echo
`, ext, hostReqs)
}

func TestValidate_CapabilityNamesAreFormatStrings(t *testing.T) {
	tests := []struct {
		name, ext, hr string
	}{
		{"amount name", "", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}]"},
		{"attribute name", "", "      attributes: [{name: \"{{Param.AttrName}}\", anyOf: [x]}]"},
		{"partial names", "", "      amounts: [{name: \"amount.{{Param.Value}}\", min: 1}]\n      attributes: [{name: \"attr.{{Param.Value}}\", anyOf: [x]}]"},
		{"two names that only resolve later", "", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}, {name: \"{{Param.AmountName}}\", min: 1}]"},
		{"an EXPR expression", "extensions: [EXPR]", "      amounts: [{name: \"{{ 'amount.' + Param.Value }}\", min: 1}]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := mustParse(t, hostReqTemplate(tc.ext, tc.hr))
			if errs := openjd.Validate(tmpl); len(errs) != 0 {
				t.Fatalf("Validate() = %v, want no errors", errs)
			}
		})
	}
}

func TestValidate_CapabilityNameFormatStringErrors(t *testing.T) {
	tests := []struct {
		name, ext, hr, want string
	}{
		{"an undeclared parameter", "", "      amounts: [{name: \"{{Param.Missing}}\", min: 1}]", "/steps/0/hostRequirements/amounts/0/name"},
		{"an out-of-scope reference", "", "      attributes: [{name: \"{{Session.WorkingDirectory}}\", anyOf: [x]}]", "/steps/0/hostRequirements/attributes/0/name"},
		{"an EXPR unknown symbol", "extensions: [EXPR]", "      amounts: [{name: \"{{ Param.Missing }}\", min: 1}]", "/steps/0/hostRequirements/amounts/0/name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmpl := mustParse(t, hostReqTemplate(tc.ext, tc.hr))
			assertValidationContains(t, tmpl, tc.want)
		})
	}
}

func submitHostReqTemplate(t *testing.T, ext, hr string, params map[string]string) (*openjd.SubmitResult, error) {
	t.Helper()
	st := fake.New()
	farmID, queueID := seedSubmitPrereqs(t, st)
	sub := openjd.NewSubmitter(st)
	return sub.Submit(t.Context(), hostReqTemplate(ext, hr), store.TemplateFormatYAML, openjd.SubmitOptions{
		FarmID: farmID, QueueID: queueID, Parameters: params,
	})
}

// TestSubmit_HostRequirementFormatStringsAreResolved pins that what reaches
// the scheduler is the resolved host requirement: names, amount bounds and
// attribute values alike. A bound left as "{{Param.Min}}" could never parse,
// so the step could never be scheduled.
func TestSubmit_HostRequirementFormatStringsAreResolved(t *testing.T) {
	// A format-string amount bound needs FEATURE_BUNDLE_1 (§3.3.1).
	for _, ext := range []string{"extensions: [FEATURE_BUNDLE_1]", "extensions: [EXPR, FEATURE_BUNDLE_1]"} {
		t.Run(fmt.Sprintf("ext=%q", ext), func(t *testing.T) {
			res, err := submitHostReqTemplate(t, ext,
				"      amounts: [{name: \"{{Param.AmountName}}\", min: \"{{Param.Min}}\"}]\n"+
					"      attributes: [{name: \"{{Param.AttrName}}\", anyOf: [\"{{Param.Value}}\"]}]", nil)
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			hr := res.Steps[0].HostRequirements
			if hr == nil || len(hr.Amounts) != 1 || len(hr.Attributes) != 1 {
				t.Fatalf("stored host requirements = %+v", hr)
			}
			a, at := hr.Amounts[0], hr.Attributes[0]
			if a.Name != "amount.custom" || a.Min == nil || *a.Min != "2" {
				t.Errorf("stored amount = %q min %v, want amount.custom min 2", a.Name, a.Min)
			}
			if at.Name != "attr.custom" || len(at.AnyOf) != 1 || at.AnyOf[0] != "blue" {
				t.Errorf("stored attribute = %q anyOf %q, want attr.custom anyOf [blue]", at.Name, at.AnyOf)
			}
		})
	}
}

func TestSubmit_ResolvedCapabilityNamesAreValidated(t *testing.T) {
	tests := []struct {
		name   string
		hr     string
		params map[string]string
		want   string
	}{
		{"a name without the amount prefix", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}]", map[string]string{"AmountName": "custom"}, `must begin with "amount."`},
		{"a reserved scope", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}]", map[string]string{"AmountName": "amount.worker.nonsense"}, "reserved"},
		{"names that resolve to the same capability", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}, {name: amount.CUSTOM, min: 1}]", nil, "duplicate amount capability name"},
		{"an attribute name that is too long", "      attributes: [{name: \"{{Param.AttrName}}\", anyOf: [x]}]", map[string]string{"AttrName": "attr." + strings.Repeat("a", 200)}, "/steps/0/hostRequirements/attributes/0/name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := submitHostReqTemplate(t, "", tc.hr, tc.params)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Submit() error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// TestSubmit_AmountBoundsAreStoredWithoutWhiteSpace pins that an amount bound
// written with the white space Template Schemas §7.5 allows reaches the
// scheduler as a plain number, whether or not it was a format string: the
// scheduler compares it with worker capabilities as written.
func TestSubmit_AmountBoundsAreStoredWithoutWhiteSpace(t *testing.T) {
	res, err := submitHostReqTemplate(t, "", "      amounts: [{name: amount.custom, min: \" 4 \", max: \"8\\n\"}]", nil)
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	a := res.Steps[0].HostRequirements.Amounts[0]
	if a.Min == nil || *a.Min != "4" || a.Max == nil || *a.Max != "8" {
		t.Errorf("stored bounds = %v, %v; want 4 and 8", a.Min, a.Max)
	}
}

// TestSubmit_ResolvedHostRequirementsHoldNoFormatStrings pins that what a
// host-requirement format string resolves to is checked as resolved: a
// parameter value that itself looks like a format string is not a reference
// still to be resolved, so it cannot slip past the capability-name and value
// constraints by looking like one. Neither base-spec nor EXPR substitution
// re-reads its own output, so such text would otherwise reach the scheduler,
// which could never match it.
func TestSubmit_ResolvedHostRequirementsHoldNoFormatStrings(t *testing.T) {
	tests := []struct {
		name   string
		ext    string
		hr     string
		params map[string]string
	}{
		{"an amount name", "", "      amounts: [{name: \"{{Param.AmountName}}\", min: 1}]", map[string]string{"AmountName": "{{amount.worker.vcpu}}"}},
		{"an attribute name", "", "      attributes: [{name: \"{{Param.AttrName}}\", anyOf: [x]}]", map[string]string{"AttrName": "{{nope}}"}},
		{"an attribute value", "", "      attributes: [{name: attr.custom, anyOf: [\"{{Param.Value}}\"]}]", map[string]string{"Value": "{{x}}"}},
		{"an EXPR amount name", "extensions: [EXPR]", "      amounts: [{name: \"{{ Param.AmountName }}\", min: 1}]", map[string]string{"AmountName": "{{amount.worker.vcpu}}"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := submitHostReqTemplate(t, tc.ext, tc.hr, tc.params)
			if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
				t.Fatalf("Submit() error = %v, want a SubmitValidationError", err)
			}
			if !strings.Contains(err.Error(), "format string") {
				t.Errorf("Submit() error = %v, want it to say the resolved text holds a format string", err)
			}
		})
	}
}

// TestSubmit_StorageLocationCoverageUsesTheResolvedComputeLocation pins that a
// step's storage-location roots are checked against the compute location it
// will run in: the resolved attr.worker.computelocation, not the
// format string that produces it.
func TestSubmit_StorageLocationCoverageUsesTheResolvedComputeLocation(t *testing.T) {
	template := func(ext, anyOf, site string) string {
		return fmt.Sprintf(`
specificationVersion: jobtemplate-2023-09
%s
name: LocJob
parameterDefinitions:
  - {name: Site, type: STRING, default: %s}
steps:
  - name: Step1
    hostRequirements:
      attributes: [{name: attr.worker.computelocation, anyOf: %s}]
    script:
      actions:
        onRun: {command: cp, args: ["loc://site_assets/a.ma", "b.ma"]}
`, ext, site, anyOf)
	}
	submit := func(t *testing.T, ext, anyOf, site string) error {
		t.Helper()
		st := fake.New()
		farmID, queueID := seedSubmitPrereqs(t, st)
		if _, err := st.CreateStorageLocation(t.Context(), store.StorageLocation{
			ID: "loc-1", Name: "site_assets", Type: store.StorageLocationTypeFilesystem,
			Roots: map[string]string{"windows_workers": `Z:\assets`},
		}); err != nil {
			t.Fatal(err)
		}
		_, err := openjd.NewSubmitter(st).Submit(t.Context(), template(ext, anyOf, site), store.TemplateFormatYAML, openjd.SubmitOptions{
			FarmID: farmID, QueueID: queueID,
		})
		return err
	}
	tests := []struct {
		name, ext, anyOf string
	}{
		{"a format string", "", `["{{Param.Site}}"]`},
		// Written with two entries, but one is skipped: only the resolved
		// list says there is one compute location.
		{"a list item that is skipped", "extensions: [EXPR]", `["{{ null }}", "{{ Param.Site }}"]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := submit(t, tc.ext, tc.anyOf, "windows_workers"); err != nil {
				t.Errorf("Submit() with a covered resolved compute location = %v, want nil", err)
			}
			err := submit(t, tc.ext, tc.anyOf, "linux_workers")
			if err == nil || !strings.Contains(err.Error(), `no root for compute location "linux_workers"`) {
				t.Errorf("Submit() with an uncovered resolved compute location = %v, want a coverage error naming it", err)
			}
		})
	}
}

// Template Schemas §3.3.2.1 and Expression Language §1.3.2: under EXPR an
// anyOf or allOf entry is a list item, typed string? | list[string], so an
// entry that resolves to null is skipped and one that resolves to a list is
// flattened. An allOf for a single-valued attribute such as
// attr.worker.os.family may hold at most one value, and when an entry holds
// {{ }} that is counted after resolution, at Job creation.

// osFamilyAllOf is a host-requirement block requiring allOf of
// attr.worker.os.family.
func osFamilyAllOf(allOf string) string {
	return "      attributes: [{name: attr.worker.os.family, allOf: " + allOf + "}]"
}

func submitOSFamilyAllOf(t *testing.T, allOf string, params map[string]string) (*openjd.SubmitResult, error) {
	t.Helper()
	return submitHostReqTemplate(t, "extensions: [EXPR]", osFamilyAllOf(allOf), params)
}

func TestSubmit_AllOfEntriesThatResolveToNullAreSkipped(t *testing.T) {
	const allOf = `["{{ 'linux' if Param.Value == 'blue' else null }}", "{{ 'windows' if Param.Value != 'blue' else null }}"]`
	tests := []struct {
		value, want string
	}{
		{"blue", "linux"},
		{"red", "windows"},
	}
	for _, tc := range tests {
		t.Run("Value="+tc.value, func(t *testing.T) {
			res, err := submitOSFamilyAllOf(t, allOf, map[string]string{"Value": tc.value})
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			got := res.Steps[0].HostRequirements.Attributes[0].AllOf
			if len(got) != 1 || got[0] != tc.want {
				t.Errorf("stored allOf = %q, want [%s]", got, tc.want)
			}
		})
	}
}

func TestSubmit_AnyOfListEntryIsFlattened(t *testing.T) {
	res, err := submitHostReqTemplate(t, "extensions: [EXPR]",
		"      attributes: [{name: attr.custom, anyOf: [red, \"{{ [Param.Value, 'green'] }}\", \"{{ null }}\"]}]", nil)
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	got := res.Steps[0].HostRequirements.Attributes[0].AnyOf
	if want := []string{"red", "blue", "green"}; !slices.Equal(got, want) {
		t.Errorf("stored anyOf = %q, want %q", got, want)
	}
}

func TestSubmit_SingleValueAllOfIsCountedAfterResolution(t *testing.T) {
	_, err := submitOSFamilyAllOf(t, `["{{ 'linux' }}", "{{ 'windows' if Param.Value == 'blue' else null }}"]`, nil)
	if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
		t.Fatalf("Submit() error = %v, want a SubmitValidationError", err)
	}
	if !strings.Contains(err.Error(), `resolve step "Step1": /steps/0/hostRequirements/attributes/0/allOf:`) ||
		!strings.Contains(err.Error(), "cannot require 2") {
		t.Errorf("Submit() error = %v, want the allOf count refused after resolution", err)
	}
}

func TestSubmit_ReservedAttributeValueIsCheckedAfterResolution(t *testing.T) {
	_, err := submitOSFamilyAllOf(t, `["{{ 'solaris' if Param.Value == 'blue' else null }}"]`, nil)
	if err == nil {
		t.Fatal("Submit() error = nil, want the resolved value refused")
	}
	if !strings.Contains(err.Error(), `resolve step "Step1"`) || !strings.Contains(err.Error(), `value "solaris" is not allowed`) {
		t.Errorf("Submit() error = %v, want the resolved value refused", err)
	}
}

// TestSubmit_ReservedAttributeFormatStringWithoutEXPR pins that the reserved
// value check applies to the resolved value in a base-spec template too.
func TestSubmit_ReservedAttributeFormatStringWithoutEXPR(t *testing.T) {
	res, err := submitHostReqTemplate(t, "",
		"      attributes: [{name: attr.worker.os.family, allOf: [\"{{Param.Value}}\"]}]",
		map[string]string{"Value": "linux"})
	if err != nil {
		t.Fatalf("Submit() error = %v", err)
	}
	if got := res.Steps[0].HostRequirements.Attributes[0].AllOf; !slices.Equal(got, []string{"linux"}) {
		t.Errorf("stored allOf = %q, want [linux]", got)
	}
}

// Template Schemas §3.3.2 and §3.3 item 3: an anyOf or allOf needs at least
// one value, after resolution as when written, so one whose entries all
// resolve to nothing is refused at Job creation, naming the step and the
// attribute, even when the attribute's other field has values.
func TestSubmit_FieldResolvingToNoValuesIsRefused(t *testing.T) {
	tests := []struct {
		name, hr, want string
	}{
		{
			"an allOf whose only entry is null",
			osFamilyAllOf(`["{{ null }}"]`),
			`/attributes/0/allOf: allOf of "attr.worker.os.family" has no values once resolved`,
		},
		{
			"an anyOf that is an empty list beside an allOf",
			`      attributes: [{name: attr.custom, anyOf: ["{{ [] }}"], allOf: [red]}]`,
			`/attributes/0/anyOf: anyOf of "attr.custom" has no values once resolved`,
		},
		{
			"an anyOf of nulls beside an allOf",
			`      attributes: [{name: attr.worker.os.family, anyOf: ["{{ null }}", "{{ null }}"], allOf: [linux]}]`,
			`/attributes/0/anyOf: anyOf of "attr.worker.os.family" has no values once resolved`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := submitHostReqTemplate(t, "extensions: [EXPR]", tc.hr, nil)
			if _, ok := errors.AsType[*openjd.SubmitValidationError](err); !ok {
				t.Fatalf("Submit() error = %v, want a SubmitValidationError", err)
			}
			if !strings.Contains(err.Error(), `resolve step "Step1": /steps/0/hostRequirements`+tc.want) {
				t.Errorf("Submit() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestValidate_LiteralSingleValueAllOfIsRefused(t *testing.T) {
	assertValidationContains(t, mustParse(t, hostReqTemplate("", osFamilyAllOf(`[linux, windows]`))), "cannot require 2")
}

// Expression Language §1.3.2: a null in an optional field means the field was
// not given, so an amount keeps only its other bound.
func TestSubmit_AmountBoundThatResolvesToNullIsOmitted(t *testing.T) {
	const ext = "extensions: [EXPR, FEATURE_BUNDLE_1]"
	const optional = "\"{{ Param.Min if Param.Min > 0 else null }}\""
	for _, tc := range []struct {
		name, bounds, min string
		wantMin, wantMax  string // empty for a bound not stored
		wantErr           string
	}{
		{"null max", "min: 1, max: " + optional, "0", "1", "", ""},
		{"max given", "min: 1, max: " + optional, "4", "1", "4", ""},
		{"null min", "max: 8, min: " + optional, "0", "", "8", ""},
		{"no bound left", "min: " + optional, "0", "", "", "at least one of min or max must be provided"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := submitHostReqTemplate(t, ext,
				"      amounts: [{name: amount.custom, "+tc.bounds+"}]", map[string]string{"Min": tc.min})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Submit() error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Submit() error = %v", err)
			}
			a := res.Steps[0].HostRequirements.Amounts[0]
			if got := boundText(a.Min); got != tc.wantMin {
				t.Errorf("min = %q, want %q", got, tc.wantMin)
			}
			if got := boundText(a.Max); got != tc.wantMax {
				t.Errorf("max = %q, want %q", got, tc.wantMax)
			}
		})
	}
}

func boundText(b *string) string {
	if b == nil {
		return ""
	}
	return *b
}

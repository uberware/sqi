// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"encoding/json"
	"errors"
	"strings"
)

// ── Environment directive prefixes ────────────────────────────────────────────

// Recognized OpenJD environment-mutation directive prefixes. An environment's
// onEnter action prints them on stdout to change the variables of the actions
// that follow, until that environment exits. Printed by an onExit action or by a
// task's onRun they change no variable, but a redacted value is still registered
// for scrubbing.
const (
	prefixEnv         = "openjd_env:"
	prefixRedactedEnv = "openjd_redacted_env:"
	prefixUnsetEnv    = "openjd_unset_env:"
)

// Why a directive line is malformed. The texts are fixed so that no part of the
// line, which may hold a secret, reaches a log through an error.
var (
	errNoEquals = errors.New("want NAME=value")
	errBadName  = errors.New("a variable name is letters, digits and underscores, and does not start with a digit")
	errBadJSON  = errors.New("a value starting with a double quote must be one JSON string holding NAME=value")
	errNUL      = errors.New("the value contains a NUL character")
)

// ── EnvOp ─────────────────────────────────────────────────────────────────────

// EnvOpKind classifies an [EnvOp] as either a set (assign/override) or an unset
// (remove) operation on the session environment.
type EnvOpKind int

const (
	// EnvOpSet sets or overrides an environment variable to Value.
	EnvOpSet EnvOpKind = iota
	// EnvOpUnset removes an environment variable.
	EnvOpUnset
)

// EnvOp is a single parsed environment-mutation directive.
//
//   - Kind reports whether the variable is being set or unset.
//   - Name is the (validated) environment variable name.
//   - Value is the variable value (set only; empty for unset).
//   - Raw is the value as printed (set only): for the JSON string form, the
//     undecoded text between the separating '=' and the closing quote;
//     otherwise the same as Value.
//   - Redacted is true when the value originated from openjd_redacted_env and
//     therefore must never be written to logs in cleartext.
type EnvOp struct {
	Kind     EnvOpKind
	Name     string
	Value    string
	Raw      string
	Redacted bool
}

// IsRedactedEnvDirective reports whether line, with surrounding whitespace
// trimmed as [ParseEnvDirective] trims it, starts an openjd_redacted_env
// directive, well-formed or not. Such a line is printed with a secret in the
// clear.
func IsRedactedEnvDirective(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), prefixRedactedEnv)
}

// ParseEnvDirective classifies a single stdout line as one of the three OpenJD
// environment directives — openjd_env, openjd_redacted_env, openjd_unset_env —
// and returns the parsed mutation. found is true when the line starts with one
// of the three prefixes; err is set when such a line is malformed, in which
// case op is the zero value. The error never quotes the line.
//
// Surrounding whitespace is trimmed. A set directive's payload is either
// NAME=value or, when it starts with a double quote, one JSON string holding
// NAME=value. It is split on the first '=' so values may themselves contain
// '='. For unset the payload is the bare variable name. Names must be
// non-empty, start with a non-digit, and contain only ASCII letters, digits,
// and underscores (OpenJD's env-name rule). A value may not contain NUL.
func ParseEnvDirective(line string) (op EnvOp, found bool, err error) {
	line = strings.TrimSpace(line)

	if payload, ok := strings.CutPrefix(line, prefixRedactedEnv); ok {
		op, err = parseSetDirective(payload, true)
		return op, true, err
	}
	if payload, ok := strings.CutPrefix(line, prefixEnv); ok {
		op, err = parseSetDirective(payload, false)
		return op, true, err
	}
	if payload, ok := strings.CutPrefix(line, prefixUnsetEnv); ok {
		name := strings.TrimSpace(payload)
		if !validEnvName(name) {
			return EnvOp{}, true, errBadName
		}
		return EnvOp{Kind: EnvOpUnset, Name: name}, true, nil
	}
	return EnvOp{}, false, nil
}

// parseSetDirective parses the payload of a set directive, in either form.
func parseSetDirective(payload string, redacted bool) (EnvOp, error) {
	text := strings.TrimSpace(payload)
	// quoted is the undecoded content of the JSON string form.
	var quoted string
	isJSON := strings.HasPrefix(text, `"`)
	if isJSON {
		var decoded string
		if err := json.Unmarshal([]byte(text), &decoded); err != nil {
			return EnvOp{}, errBadJSON
		}
		quoted, text = text[1:len(text)-1], decoded
	}
	name, value, ok := strings.Cut(text, "=")
	switch {
	case !ok:
		return EnvOp{}, errNoEquals
	case !validEnvName(name):
		return EnvOp{}, errBadName
	case strings.ContainsRune(value, 0):
		return EnvOp{}, errNUL
	}
	raw := value
	if isJSON {
		raw = rawValue(quoted)
	}
	return EnvOp{
		Kind:     EnvOpSet,
		Name:     name,
		Value:    value,
		Raw:      raw,
		Redacted: redacted,
	}, nil
}

// rawValue is the value part of a JSON string form's undecoded content: what
// follows the separator, which is printed as '=' or as its \u003d escape. The
// content before it is a valid name, so the first of either is the separator.
func rawValue(quoted string) string {
	const escaped = `\u003d`
	for i := range len(quoted) {
		if quoted[i] == '=' {
			return quoted[i+1:]
		}
		if end := i + len(escaped); end <= len(quoted) && strings.EqualFold(quoted[i:end], escaped) {
			return quoted[end:]
		}
	}
	return quoted // not reached: the decoded text holds a separator
}

// validEnvName reports whether name is a plausible environment variable name per
// OpenJD's rule: non-empty, first character a non-digit, and every character an
// ASCII letter, digit, or underscore.
func validEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
			// always allowed
		case c >= '0' && c <= '9':
			if i == 0 {
				return false // first character must not be a digit
			}
		default:
			return false
		}
	}
	return true
}

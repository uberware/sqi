// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/go-chi/chi/v5"
)

// nameParam reads the {name} path parameter and URL-decodes it. Product and
// preset names carry an optional '/' namespace (e.g. "testing/render-simulator")
// that browsers send percent-encoded as %2F; chi does not decode path params,
// so callers must unescape. An undecodable value falls back to the raw param
// (which then matches no stored name).
func nameParam(r *http.Request) string {
	raw := chi.URLParam(r, "name")
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// parseParameterQuery reads raw submit's parameters query value: a JSON object
// of job-parameter values. It returns nil when the request has none, and a
// problem for a 400 when the value is repeated, is not JSON or is not an
// object.
func parseParameterQuery(query url.Values) (raw map[string]json.RawMessage, problem string) {
	vals, ok := query["parameters"]
	if !ok {
		return nil, ""
	}
	if len(vals) > 1 {
		return nil, "parameters may be given once"
	}
	if err := json.Unmarshal([]byte(vals[0]), &raw); err != nil || raw == nil {
		return nil, "parameters must be a JSON object"
	}
	return raw, ""
}

// decodeParameterObject turns a JSON object of job-parameter values into the
// text the binder takes and the set of names given as numbers. A string is its
// text, a number its JSON text, and an array its compact JSON text, the form a
// LIST value takes as text. Any other value is a problem for a 422 naming the
// first such parameter in name order, so the answer is the same on every run.
func decodeParameterObject(raw map[string]json.RawMessage) (values map[string]string, numbers map[string]bool, problem string) {
	if len(raw) == 0 {
		return nil, nil, ""
	}
	values = make(map[string]string, len(raw))
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		msg := raw[name]
		dec := json.NewDecoder(bytes.NewReader(msg))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, nil, fmt.Sprintf("parameter %q must be a string, number or array", name)
		}
		switch v := v.(type) {
		case string:
			values[name] = v
		case json.Number:
			values[name] = v.String()
			if numbers == nil {
				numbers = make(map[string]bool)
			}
			numbers[name] = true
		case []any:
			var b bytes.Buffer
			if err := json.Compact(&b, msg); err != nil {
				return nil, nil, fmt.Sprintf("parameter %q must be a string, number or array", name)
			}
			values[name] = b.String()
		default:
			return nil, nil, fmt.Sprintf("parameter %q must be a string, number or array", name)
		}
	}
	return values, numbers, ""
}

// givenBothWays returns a problem for a 400 when a name in the parameters
// object is also given as a param.* key, naming the first such name in name
// order. It is checked before the object's values, so a name given both ways
// is that 400 whatever its value.
func givenBothWays(text map[string]string, raw map[string]json.RawMessage) string {
	if len(text) == 0 {
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(raw)) {
		if _, dup := text[name]; dup {
			return fmt.Sprintf("parameter %q is given both as param.%s and in parameters", name, name)
		}
	}
	return ""
}

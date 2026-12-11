// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestRetryOverridesJSON_FlatWire pins that the five retry overrides are flat
// keys of the object that carries them and that an unset override is absent
// rather than null.
func TestRetryOverridesJSON_FlatWire(t *testing.T) {
	// A farm response with the overrides in the order of the farm's own fields.
	// Embedding puts the five overrides first in the encoded object; the set of
	// keys and values is the same.
	const legacyFull = `{"id":"f1","name":"farm","max_concurrent_tasks":4,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z",` +
		`"max_attempts":3,"retry_delay_seconds":10,"failure_limit":5,` +
		`"worker_failure_limit":2,"worker_failure_cooldown_seconds":600,` +
		`"stall_timeout_seconds":900}`
	const legacyNone = `{"id":"f1","name":"farm","max_concurrent_tasks":4,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}`
	const full = `{"max_attempts":3,"retry_delay_seconds":10,"failure_limit":5,` +
		`"worker_failure_limit":2,"worker_failure_cooldown_seconds":600,` +
		`"id":"f1","name":"farm","max_concurrent_tasks":4,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z",` +
		`"stall_timeout_seconds":900}`

	for name, c := range map[string]struct{ legacy, golden string }{
		"all five set": {legacyFull, full},
		"none set":     {legacyNone, legacyNone},
	} {
		t.Run(name, func(t *testing.T) {
			var resp farmResponse
			if err := json.Unmarshal([]byte(c.legacy), &resp); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(resp)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.golden {
				t.Fatalf("wire differs\n got: %s\nwant: %s", got, c.golden)
			}
			var gm, lm map[string]any
			if err := json.Unmarshal(got, &gm); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(c.legacy), &lm); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gm, lm) {
				t.Fatalf("keys or values differ from the response with the overrides in field order\n got: %v\nwant: %v", gm, lm)
			}
		})
	}

	// Requests accept every override at the top level.
	for _, dst := range []any{&createFarmRequest{}, &updateFarmRequest{}, &createQueueRequest{}, &updateQueueRequest{}, &patchJobRequest{}, &submitProductRequest{}} {
		if err := json.Unmarshal([]byte(`{"max_attempts":3,"retry_delay_seconds":10,"failure_limit":5,"worker_failure_limit":2,"worker_failure_cooldown_seconds":600}`), dst); err != nil {
			t.Fatalf("%T: %v", dst, err)
		}
		b, err := json.Marshal(dst)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if m["max_attempts"] != float64(3) || m["worker_failure_cooldown_seconds"] != float64(600) {
			t.Fatalf("%T did not round-trip the overrides flat: %s", dst, b)
		}
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import "unicode/utf8"

// MaxReasonBytes bounds a reason stored with a worker: the reason an operator
// gives for a disable, and the health reason a worker reports on its
// heartbeat.
const MaxReasonBytes = 1000

// reasonCutMark marks a reason [TruncateReason] cut.
const reasonCutMark = "…"

// TruncateReason returns reason cut to at most [MaxReasonBytes] bytes, never
// inside a UTF-8 character, with the cut marked by an ellipsis. A reason
// within the bound is returned unchanged.
func TruncateReason(reason string) string {
	if len(reason) <= MaxReasonBytes {
		return reason
	}
	cut := MaxReasonBytes - len(reasonCutMark)
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut] + reasonCutMark
}

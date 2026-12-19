// SPDX-License-Identifier: AGPL-3.0-or-later

package expr

import (
	"errors"
	"strings"
	"testing"
)

// TestSizeOf_ChargesCarriedFloatText pins that a float's carried text counts
// toward its section 1.3.9 size. Without it, a long literal or round(x, N)
// repeated in a list renders to far more text than the memory limit admits.
func TestSizeOf_ChargesCarriedFloatText(t *testing.T) {
	text := "1." + strings.Repeat("0", 9000)
	if got, want := sizeOf(floatRendered(1, text)), valueHeaderBytes+int64(len(text)); got != want {
		t.Errorf("sizeOf(float carrying %d bytes) = %d, want %d", len(text), got, want)
	}
	if got := sizeOf(Float(1)); got != valueHeaderBytes {
		t.Errorf("sizeOf(Float(1)) = %d, want %d", got, valueHeaderBytes)
	}
}

// TestMemoryLimit_BoundsRepeatedFloatText pins the effect: a list repeating a
// float with long carried text is refused by the default memory limit rather
// than rendering hundreds of megabytes.
func TestMemoryLimit_BoundsRepeatedFloatText(t *testing.T) {
	for _, src := range []string{
		"[1." + strings.Repeat("0", 9000) + "] * 15000",
		"[round(1.0, 100000)] * 1000",
	} {
		_, err := evalSrc(t, src, nil)
		if !errors.Is(err, errMemoryLimit) {
			t.Errorf("Eval(%.20s...) error = %v, want a memory-limit error", src, err)
		}
	}
}

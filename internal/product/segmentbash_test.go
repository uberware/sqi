// SPDX-License-Identifier: AGPL-3.0-or-later

package product_test

import (
	"slices"
	"strings"
	"testing"
)

// TestSegmentBashJoinScriptHasLFEndings checks that the join script of
// ffmpeg-segment-transcode-bash has LF line endings and that the preset
// declares only EXPR. Git Bash accepts a CRLF script but other builds of bash may not, and a worker writes an
// embedded file that sets no endOfLine exactly as the template gives it, on
// Windows too. Setting endOfLine requires FEATURE_BUNDLE_1, which a 0.6 server
// rejects.
func TestSegmentBashJoinScriptHasLFEndings(t *testing.T) {
	tmpl := parsedPresetTemplate(t, "ffmpeg-segment-transcode-bash")

	if want := []string{"EXPR"}; !slices.Equal(tmpl.Extensions, want) {
		t.Errorf("extensions = %q, want %q", tmpl.Extensions, want)
	}
	join := tmpl.Steps[len(tmpl.Steps)-1].Script.EmbeddedFiles[0].Data
	if !strings.HasPrefix(join, "#!/usr/bin/env bash\n") || strings.Contains(join, "\r") {
		t.Errorf("join script does not have LF line endings: %q", join)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

// Command presetgen publishes the repo's authored presets (presets/sqi/*.yaml
// by default, or the directory -presets names) into a checkout of the
// preset-library repo: under v2/, it writes each definition file as
// <subdir>/<name>/<version>.yaml and adds its entry to index.json, keeping
// earlier versions, presets this repo does not have and foreign entries. A
// preset changed without a new version fails the run. It is a release-time tool
// (see the publish-presets job in .github/workflows/release.yml), not a shipped
// binary.
//
// Usage:
//
//	presetgen -presets presets/sqi -out /path/to/sqi-presets [-subdir sqi]
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/uberware/sqi/internal/presetgen"
)

func main() {
	presetsDir := flag.String("presets", "presets/sqi", "directory of authored preset YAML files")
	outDir := flag.String("out", "", "preset-library checkout directory to write into (required)")
	subdir := flag.String("subdir", "sqi", "definition path prefix under v2/")
	flag.Parse()

	if *outDir == "" {
		fmt.Fprintln(os.Stderr, "presetgen: -out is required")
		flag.Usage()
		os.Exit(2)
	}
	if err := presetgen.Publish(*presetsDir, *outDir, *subdir); err != nil {
		fmt.Fprintf(os.Stderr, "presetgen: %v\n", err)
		os.Exit(1)
	}
}

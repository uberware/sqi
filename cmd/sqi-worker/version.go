// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/uberware/sqi/internal/version"
)

// versionCmd prints build metadata embedded by the release toolchain.
// Variables live in internal/version so the Makefile ldflags can target them
// at the standard path (github.com/uberware/sqi/internal/version.Version …).
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print version and build metadata",
	Long:  `Print the sqi-worker version, git commit, build date, Go runtime version and worker wire-protocol version.`,
	Run: func(_ *cobra.Command, _ []string) {
		version.Fprint(os.Stdout, "sqi-worker")
	},
}

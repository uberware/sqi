// SPDX-License-Identifier: AGPL-3.0-or-later

// Package version holds build-time metadata injected by the release toolchain.
//
// Variables are set via -ldflags at build time (see Makefile and
// .goreleaser.yaml). Local development builds fall back to "dev" / "unknown".
//
// Example ldflags (from the Makefile):
//
//	-X github.com/uberware/sqi/internal/version.Version=v0.1.0
//	-X github.com/uberware/sqi/internal/version.Commit=abc1234
//	-X github.com/uberware/sqi/internal/version.BuildDate=2026-05-29T12:00:00Z
//	-X github.com/uberware/sqi/internal/version.GoVersion=go1.26.3
package version

import (
	"fmt"
	"io"

	"github.com/uberware/sqi/internal/worker/protocol"
)

// Version is the semantic version tag, e.g. "v0.1.0" or "dev".
var Version = "dev"

// Commit is the short git commit hash of the build.
var Commit = "unknown"

// BuildDate is the UTC timestamp of the build in RFC 3339 format.
var BuildDate = "unknown"

// GoVersion is the Go toolchain version used to build the binary.
var GoVersion = "unknown"

// Info is an immutable snapshot of the build metadata, suitable for injection
// into consumers (e.g. the API layer) that should not read the package
// variables directly so they can be tested deterministically.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoVersion string `json:"go_version"`
	// ProtocolVersion is the worker wire-protocol version this build speaks
	// ([protocol.ProtocolVersion]). A worker, or a simulated one, built with a
	// different value has every message discarded by the server.
	ProtocolVersion string `json:"protocol_version"`
}

// Get returns the current build metadata as an [Info].
func Get() Info {
	return Info{
		Version:         Version,
		Commit:          Commit,
		BuildDate:       BuildDate,
		GoVersion:       GoVersion,
		ProtocolVersion: protocol.ProtocolVersion,
	}
}

// Fprint writes the build metadata to w as a binary's version command prints
// it, headed by the binary's name.
func Fprint(w io.Writer, binary string) {
	i := Get()
	fmt.Fprintf(w, "%s %s\n", binary, i.Version)
	fmt.Fprintf(w, "  commit:   %s\n", i.Commit)
	fmt.Fprintf(w, "  built:    %s\n", i.BuildDate)
	fmt.Fprintf(w, "  go:       %s\n", i.GoVersion)
	fmt.Fprintf(w, "  protocol: %s\n", i.ProtocolVersion)
}

// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build presetlib

// Package presetlib_test validates the published preset library against the
// validator in this working tree.
//
// The copy published at uberware.github.io/sqi-presets is refreshed only on
// release. A validator change that tightens what a preset may contain (for
// example, a PATH parameter may not use LINE_EDIT) can be applied to every
// preset in this repo in the same change, but the published copy stays
// invalid until the next release, and nothing else reports it: the list page
// renders from the index (which needs no validation) and only the detail page
// parses, so the first signal is a user clicking a preset and getting an
// error.
//
// This test runs the published bytes through the path the server uses
// (presetlib.FetchDefinition, which pins the sha256 and then calls
// product.ParseDefinition), so a validator change that invalidates published
// content fails here rather than in a user's browser.
//
// Build tag `presetlib` keeps it out of `make ci`, because it needs the
// network. Run it with `make test-preset-library`.
package presetlib_test

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/presetgen"
	"github.com/uberware/sqi/internal/presetlib"
	"github.com/uberware/sqi/internal/product"
)

// defaultIndexURL mirrors config.Defaults()' preset_library.url. Duplicated
// rather than imported so this test validates what operators get by default,
// and fails if that default is repointed.
const defaultIndexURL = "https://uberware.github.io/sqi-presets/v2/index.json"

// indexURL is the library under test. SQI_TEST_PRESET_LIBRARY_URL points it at
// a staging index or a local file server.
func indexURL() string {
	if u := os.Getenv("SQI_TEST_PRESET_LIBRARY_URL"); u != "" {
		return u
	}
	return defaultIndexURL
}

// unreachable reports whether err is a transport failure rather than a verdict
// about the content. An offline runner skips; invalid content fails. Treating
// the two alike would let a real breakage hide behind a network failure.
func unreachable(err error) bool {
	var dnsErr *net.DNSError
	var opErr *net.OpError
	return errors.As(err, &dnsErr) || errors.As(err, &opErr) || errors.Is(err, context.DeadlineExceeded)
}

// validateOptions mirrors what the preset routes pass in production: limits
// enforced, EXPR budget left at its defaults (this test has no operator
// configuration to offer), and a generous deadline, since this validates a
// whole library rather than serving one request.
func validateOptions() product.ValidateOptions {
	return product.ValidateOptions{EnforceLimits: true}
}

// fetchPublished fetches the index under test, skipping the test when the
// library cannot be reached.
func fetchPublished(ctx context.Context, t *testing.T, svc *presetlib.Service) []presetlib.IndexEntry {
	t.Helper()
	entries, err := svc.FetchIndex(ctx, true)
	if err != nil {
		if unreachable(err) {
			t.Skipf("preset library %s unreachable, skipping: %v", indexURL(), err)
		}
		t.Fatalf("fetch index %s: %v", indexURL(), err)
	}
	return entries
}

func TestPublishedPresets_ValidateAgainstThisTree(t *testing.T) {
	url := indexURL()
	svc := presetlib.New(url, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	entries := fetchPublished(ctx, t, svc)
	if len(entries) == 0 {
		t.Fatalf("preset library %s lists no presets", url)
	}
	// The library keeps every version of a preset. This tree has to run the one
	// a server built from it would be offered.
	selected, _ := presetlib.Select(entries, "dev")
	t.Logf("validating %d published presets from %s", len(selected), url)

	for _, sel := range selected {
		entry := sel.Entry
		t.Run(entry.Name, func(t *testing.T) {
			// FetchDefinition is the production path: it verifies the index's
			// sha256 before parsing, so this also catches a definition that
			// drifted from the fingerprint the index vouches for.
			if _, err := svc.FetchDefinition(ctx, entry, validateOptions()); err != nil {
				if unreachable(err) {
					t.Skipf("definition %s unreachable: %v", entry.Definition, err)
				}
				t.Errorf("published preset %q no longer validates against this tree.\n"+
					"  definition: %s\n"+
					"  error: %v\n"+
					"This means the published library is stale relative to the validator in\n"+
					"this working tree. Publish the corrected presets (the release workflow\n"+
					"regenerates the library from presets/), or, if the validator change was\n"+
					"unintended, revert it.", entry.Name, entry.Definition, err)
			}
		})
	}
}

// TestPublishedPresets_VersionsAreBumped fails when a preset in this tree
// differs from what is published under its version, or is below a published
// version: the next publish would be refused.
func TestPublishedPresets_VersionsAreBumped(t *testing.T) {
	url := indexURL()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	index := presetgen.Index{Presets: fetchPublished(ctx, t, presetlib.New(url, time.Minute))}
	for _, namespace := range []string{"sqi", "testing"} {
		t.Run(namespace, func(t *testing.T) {
			generated, err := presetgen.Build("../../presets/"+namespace, namespace)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if _, err := presetgen.Merge(index, generated, namespace); err != nil {
				t.Errorf("presets/%s cannot be published over %s: %v", namespace, url, err)
			}
		})
	}
}

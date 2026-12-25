// SPDX-License-Identifier: AGPL-3.0-or-later

package presetlib_test

import (
	"slices"
	"testing"

	"github.com/uberware/sqi/internal/presetlib"
)

func TestServerMeets(t *testing.T) {
	tests := []struct {
		server  string
		minimum string
		want    bool
	}{
		{"v0.6.0", "0.7.0", false},
		{"0.6.9", "0.7.0", false},
		{"v0.6.0-rc1", "0.7.0", false},
		{"v0.7.0", "0.7.0", true},
		{"v0.7.0-rc2", "0.7.0", true},
		{"v0.10.0", "0.7.0", true},
		{"v1.0.0", "0.7.0", true},
		// Builds that are not a release meet every minimum.
		{"dev", "0.7.0", true},
		{"", "0.7.0", true},
		{"abc1234", "0.7.0", true},
		{"v0.6.0-12-gabc1234", "0.7.0", true},
		{"v0.6.0-dirty", "0.7.0", true},
		{"v0.6.0", "", true},
		{"v0.6.0", "soon", false},
	}
	for _, tc := range tests {
		t.Run(tc.server+" "+tc.minimum, func(t *testing.T) {
			if got := presetlib.ServerMeets(tc.server, tc.minimum); got != tc.want {
				t.Errorf("ServerMeets(%q, %q) = %v, want %v", tc.server, tc.minimum, got, tc.want)
			}
		})
	}
}

func TestParseSemver(t *testing.T) {
	if v, ok := presetlib.ParseSemver("1.10.0"); !ok || v != (presetlib.Semver{1, 10, 0}) {
		t.Errorf("ParseSemver(1.10.0) = %v, %v", v, ok)
	}
	for _, s := range []string{"2", "1.2", "v1.2.0", "1.2.0-rc1", "", "-1.0.0", "+1.0.0", "1.0.0.0", "1..0"} {
		if _, ok := presetlib.ParseSemver(s); ok {
			t.Errorf("ParseSemver(%q) succeeded, want failure", s)
		}
	}
}

func TestSelect(t *testing.T) {
	entry := func(name, version, minimum string) presetlib.IndexEntry {
		return presetlib.IndexEntry{Name: name, Version: version, MinSqiVersion: minimum}
	}
	type picked struct {
		name, version string
		eligible      bool
	}
	tests := []struct {
		name    string
		server  string
		entries []presetlib.IndexEntry
		want    []picked
		skipped []string // versions
	}{
		{
			name:    "numeric order",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "1.9.0", ""), entry("a", "1.10.0", "")},
			want:    []picked{{"a", "1.10.0", true}},
		},
		{
			name:    "older server gets the older version",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "1.0.0", ""), entry("a", "1.1.0", "0.8.0")},
			want:    []picked{{"a", "1.0.0", true}},
		},
		{
			name:    "new enough server gets the new version",
			server:  "v0.8.0",
			entries: []presetlib.IndexEntry{entry("a", "1.0.0", ""), entry("a", "1.1.0", "0.8.0")},
			want:    []picked{{"a", "1.1.0", true}},
		},
		{
			name:    "nothing eligible lists the lowest minimum",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "2.0.0", "0.9.0"), entry("a", "1.0.0", "0.8.0")},
			want:    []picked{{"a", "1.0.0", false}},
		},
		{
			name:    "unparseable versions are listed as they are",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "2", ""), entry("b", "", "")},
			want:    []picked{{"a", "2", true}, {"b", "", true}},
		},
		{
			name:    "parseable beats unparseable",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "2", ""), entry("a", "1.0.0", "")},
			want:    []picked{{"a", "1.0.0", true}},
		},
		{
			name:    "bad minimum is skipped",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "1.0.0", ""), entry("a", "1.1.0", "soon")},
			want:    []picked{{"a", "1.0.0", true}},
			skipped: []string{"1.1.0"},
		},
		{
			name:    "only a bad minimum",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "1.0.0", "soon")},
			skipped: []string{"1.0.0"},
		},
		{
			name:    "order of first appearance",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("b", "1.0.0", ""), entry("a", "1.0.0", "")},
			want:    []picked{{"b", "1.0.0", true}, {"a", "1.0.0", true}},
		},
		{
			name:    "equal versions keep the first",
			server:  "v0.7.0",
			entries: []presetlib.IndexEntry{entry("a", "x", ""), entry("a", "y", "")},
			want:    []picked{{"a", "x", true}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected, skipped := presetlib.Select(tc.entries, tc.server)
			var got []picked
			for _, s := range selected {
				got = append(got, picked{s.Entry.Name, s.Entry.Version, s.Eligible})
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("selected = %v, want %v", got, tc.want)
			}
			var bad []string
			for _, e := range skipped {
				bad = append(bad, e.Version)
			}
			if !slices.Equal(bad, tc.skipped) {
				t.Errorf("skipped = %v, want %v", bad, tc.skipped)
			}
		})
	}
}

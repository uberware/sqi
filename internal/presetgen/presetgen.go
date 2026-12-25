// SPDX-License-Identifier: AGPL-3.0-or-later

// Package presetgen generates a preset-library index and definition files from
// the repo's authored presets (presets/sqi/*.yaml) and publishes them into a
// library checkout. A published version is never rewritten: each preset keeps
// every version it has had, so a server too old for the newest one can still
// install an earlier one. It is the publisher counterpart to internal/presetlib
// (the server-side client): both share presetlib.IndexEntry, so the index
// written and the index read have one format. It is a release-time tool
// (cmd/presetgen), not compiled into the server or worker.
package presetgen

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/uberware/sqi/internal/fsutil"
	"github.com/uberware/sqi/internal/presetlib"
	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/yamlstrict"
)

// LayoutDir is the folder of the library checkout that Publish writes. Index
// paths are relative to it.
const LayoutDir = "v2"

var (
	// ErrVersionNotBumped means a preset changed under a version that is
	// already published.
	ErrVersionNotBumped = errors.New("presetgen: preset changed without a new version")
	// ErrVersionLowered means a preset's version is below one already published.
	ErrVersionLowered = errors.New("presetgen: preset version is lower than a published one")
	// ErrNameTaken means two presets would publish under one name.
	ErrNameTaken = errors.New("presetgen: preset name is already taken")
)

// Generated is one published preset: its index entry, the path it is written to
// under LayoutDir (e.g. "sqi/blender-batch-render/1.0.0.yaml"), and the raw
// definition bytes served at that path.
type Generated struct {
	Entry presetlib.IndexEntry
	Path  string
	Data  []byte
}

// Index is the library index document. It mirrors presetlib's internal index
// shape ({"presets": [...]}) using the exported IndexEntry.
type Index struct {
	Presets []presetlib.IndexEntry `json:"presets"`
}

// Build reads every *.yaml in presetsDir, validates it against the product
// schema (a malformed preset is a hard error), and returns one Generated per
// preset sorted by name. definitionDir is the path prefix under LayoutDir used
// for the index's definition field and the published file location. A version,
// or a min_sqi_version, that is not X.Y.Z is an error. The sha256 is computed
// over the raw file bytes so the served file always matches the fingerprint the
// index vouches for.
//
// macOS AppleDouble sidecars ("._name") are skipped -- see [fsutil.Glob].
func Build(presetsDir, definitionDir string) ([]Generated, error) {
	matches, err := fsutil.Glob(filepath.Join(presetsDir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("glob presets: %w", err)
	}
	out := make([]Generated, 0, len(matches))
	for _, p := range matches {
		g, err := buildOne(p, definitionDir)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Entry.Name < out[j].Entry.Name })
	return out, nil
}

// buildOne reads and validates the preset at file.
func buildOne(file, definitionDir string) (Generated, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Generated{}, fmt.Errorf("read %s: %w", file, err)
	}
	// Default EXPR limits and no deadline: this is an offline build tool run by
	// a preset-library publisher over their own files, not a request. There is
	// no operator configuration here and no elapsed time to bound.
	def, err := product.ParseDefinition(data, product.ValidateOptions{EnforceLimits: true})
	if err != nil {
		return Generated{}, fmt.Errorf("invalid preset %s: %w", file, err)
	}
	// The minimum belongs to the library, not to the product, so the product
	// parser does not read it. It is decoded strictly: a misspelled key would
	// otherwise publish the preset with no minimum.
	var library struct {
		product.DefinitionFile `yaml:",inline"`

		MinSqiVersion string `yaml:"min_sqi_version"`
	}
	if err := yamlstrict.Decode(data, &library); err != nil {
		return Generated{}, fmt.Errorf("invalid preset %s: %w", file, err)
	}
	if _, ok := presetlib.ParseSemver(def.Version); !ok {
		return Generated{}, fmt.Errorf("invalid preset %s: version %q is not X.Y.Z", file, def.Version)
	}
	if minimum := library.MinSqiVersion; minimum != "" {
		if _, ok := presetlib.ParseSemver(minimum); !ok {
			return Generated{}, fmt.Errorf("invalid preset %s: min_sqi_version %q is not X.Y.Z", file, minimum)
		}
	}
	definition := path.Join(definitionDir, def.Name, def.Version+".yaml")
	sum := sha256.Sum256(data)
	return Generated{
		Entry: presetlib.IndexEntry{
			Name:          def.Name,
			Title:         def.Title,
			Description:   def.Description,
			Category:      def.Category,
			Version:       def.Version,
			Definition:    definition,
			Sha256:        hex.EncodeToString(sum[:]),
			MinSqiVersion: library.MinSqiVersion,
		},
		Path: definition,
		Data: data,
	}, nil
}

// Merge adds the generated entries to an existing index, which may be empty.
// Entries this repo owns (definition under definitionDir/) keep every published
// version of a preset that is still generated, and lose all of one that is not;
// all other entries are preserved. A generated version equal to a published one
// must have the same sha256, and none may be lower than the highest published.
// The result is sorted by name, then version.
func Merge(existing Index, generated []Generated, definitionDir string) (Index, error) {
	byName := make(map[string]presetlib.IndexEntry, len(generated))
	for _, g := range generated {
		if _, taken := byName[g.Entry.Name]; taken {
			return Index{}, fmt.Errorf("%w: two presets are named %q", ErrNameTaken, g.Entry.Name)
		}
		byName[g.Entry.Name] = g.Entry
	}

	prefix := definitionDir + "/"
	published := map[string]bool{}
	kept := make([]presetlib.IndexEntry, 0, len(existing.Presets)+len(generated))
	for _, e := range existing.Presets {
		next, generatedName := byName[e.Name]
		if !strings.HasPrefix(e.Definition, prefix) {
			if generatedName {
				return Index{}, fmt.Errorf("%w: %q is published at %s", ErrNameTaken, e.Name, e.Definition)
			}
			kept = append(kept, e)
			continue
		}
		if !generatedName {
			continue
		}
		same, err := compareWithPublished(next, e)
		if err != nil {
			return Index{}, err
		}
		if same {
			published[e.Name] = true
		}
		kept = append(kept, e)
	}
	for _, g := range generated {
		if !published[g.Entry.Name] {
			kept = append(kept, g.Entry)
		}
	}
	slices.SortStableFunc(kept, compareEntries)
	return Index{Presets: kept}, nil
}

// compareWithPublished checks the preset about to be published against one
// published entry of the same name, and reports whether it is that very entry.
func compareWithPublished(next, published presetlib.IndexEntry) (same bool, err error) {
	newer, _ := presetlib.ParseSemver(next.Version) // Build has checked it
	older, ok := presetlib.ParseSemver(published.Version)
	if !ok {
		return false, nil
	}
	switch presetlib.CompareSemver(newer, older) {
	case -1:
		return false, fmt.Errorf("%w: %s %s is below %s",
			ErrVersionLowered, next.Name, next.Version, published.Version)
	case 0:
		if next.Sha256 != published.Sha256 {
			return false, fmt.Errorf("%w: %s %s is already published; bump its version",
				ErrVersionNotBumped, next.Name, next.Version)
		}
		return true, nil
	default:
		return false, nil
	}
}

// compareEntries orders index entries by name, then version.
func compareEntries(a, b presetlib.IndexEntry) int {
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	return presetlib.CompareVersions(a.Version, b.Version)
}

// Publish generates the preset index + definition files from presetsDir and
// writes them under LayoutDir in libraryDir (a checkout of the library repo).
// Nothing outside LayoutDir is touched, no published version file is rewritten
// with other bytes, and on a version conflict nothing is written at all. A
// preset that is no longer generated loses its files.
func Publish(presetsDir, libraryDir, definitionDir string) error {
	generated, err := Build(presetsDir, definitionDir)
	if err != nil {
		return err
	}
	root := filepath.Join(libraryDir, LayoutDir)
	indexPath := filepath.Join(root, "index.json")
	existing, err := readIndex(indexPath)
	if err != nil {
		return err
	}
	idx, err := Merge(existing, generated, definitionDir)
	if err != nil {
		return err
	}
	if err := removeDropped(root, existing, idx, definitionDir); err != nil {
		return err
	}
	for _, g := range generated {
		dst := filepath.Join(root, filepath.FromSlash(g.Path))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, g.Data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", dst, err)
		}
	}

	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal index: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(indexPath, data, 0o644); err != nil {
		return fmt.Errorf("write index: %w", err)
	}
	return nil
}

// readIndex reads the index at file; a missing or empty one has no presets.
func readIndex(file string) (Index, error) {
	var idx Index
	data, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return idx, fmt.Errorf("read existing index: %w", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &idx); err != nil {
			return Index{}, fmt.Errorf("parse existing index: %w", err)
		}
	}
	return idx, nil
}

// removeDropped deletes the published files of every owned preset that was in
// the existing index and is not in the merged one, then the folders that leaves
// empty.
func removeDropped(root string, existing, merged Index, definitionDir string) error {
	kept := make(map[string]bool, len(merged.Presets))
	for _, e := range merged.Presets {
		kept[e.Name] = true
	}
	owned := filepath.Join(root, definitionDir)
	for _, e := range existing.Presets {
		// The path comes from the file on disk: only a clean path under this
		// namespace is ever removed.
		if kept[e.Name] || !strings.HasPrefix(e.Definition, definitionDir+"/") ||
			path.Clean(e.Definition) != e.Definition || strings.Contains(e.Definition, `\`) {
			continue
		}
		file := filepath.Join(root, filepath.FromSlash(e.Definition))
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove %s: %w", file, err)
		}
		for dir := filepath.Dir(file); dir != owned; dir = filepath.Dir(dir) {
			if os.Remove(dir) != nil {
				break // not empty
			}
		}
	}
	return nil
}

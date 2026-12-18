// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Label is an admin-curated, color-coded tag that jobs carry and products
// apply by default. Its name is unique ignoring case and keeps the case it was
// typed in.
type Label struct {
	ID          string
	Name        string
	Color       string // one of [LabelColors]
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// LabelUsage counts what carries a label: the jobs that carry it and the
// products that apply it by default.
type LabelUsage struct {
	Jobs     int
	Products int
}

// MaxLabelsPerJob is the most labels a job carries, and the most default
// labels a product applies.
const MaxLabelsPerJob = 16

// MaxLabelDescriptionLen is the longest a label's description may be, in
// characters.
const MaxLabelDescriptionLen = 200

// LabelColors is the palette a label's color is chosen from, as the keys
// stored and sent on the wire.
var LabelColors = []string{"red", "orange", "amber", "yellow", "lime", "green", "teal", "cyan", "blue", "indigo", "purple", "pink", "gray"}

// labelNamePattern is the label name rule: 1 to 32 ASCII letters, digits, '-',
// '_' or '.', starting with a letter or digit. ASCII-only keeps matching that
// ignores case the same on every backend.
var labelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)

// ValidLabelName reports whether name is a valid label name.
func ValidLabelName(name string) bool { return labelNamePattern.MatchString(name) }

// ValidLabelColor reports whether color is a key of [LabelColors].
func ValidLabelColor(color string) bool { return slices.Contains(LabelColors, color) }

// ProductLabelKey is the key a product's default labels are stored under: its
// name in lower case, so the defaults follow the product however its name is
// spelled.
func ProductLabelKey(productName string) string { return strings.ToLower(productName) }

// ASCIIToLower lowercases only the ASCII letters of s, leaving every other
// byte as it is, as SQLite's NOCASE collation and PostgreSQL's lower() on a
// COLLATE "C" column fold. strings.ToLower folds Unicode, so it would make
// "\u212Aaya" (KELVIN SIGN) equal to "kaya", which no backend does.
func ASCIIToLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

// DedupeLabelNames returns names without the repeats of a name ignoring ASCII
// case, keeping the first spelling of each in request order.
func DedupeLabelNames(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		k := ASCIIToLower(n)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, n)
	}
	return out
}

// LimitLabelNames returns names without repeats ([DedupeLabelNames]), or
// [ErrTooManyLabels] when more than [MaxLabelsPerJob] remain.
func LimitLabelNames(names []string) ([]string, error) {
	names = DedupeLabelNames(names)
	if len(names) > MaxLabelsPerJob {
		return nil, ErrTooManyLabels
	}
	return names, nil
}

// LabelFilterNames returns the label names a job list filters on
// ([ListJobsOptions.Labels]): names without blank ones, then as
// [LimitLabelNames] returns them.
func LabelFilterNames(names []string) ([]string, error) {
	return LimitLabelNames(slices.DeleteFunc(slices.Clone(names), func(n string) bool {
		return strings.TrimSpace(n) == ""
	}))
}

// LabelMatch says which jobs a job list's label filter keeps
// ([ListJobsOptions.LabelMatch]).
type LabelMatch string

const (
	// LabelMatchAll keeps the jobs that carry every named label. An empty
	// LabelMatch means the same.
	LabelMatchAll LabelMatch = "all"
	// LabelMatchAny keeps the jobs that carry at least one named label.
	LabelMatchAny LabelMatch = "any"
)

// LabelFilterTerms returns the names a job list's label filter compares
// against job labels, from names as [LabelFilterNames] returns them. A name
// that is not a valid label name ([ValidLabelName]) matches no label, so
// under [LabelMatchAny] it is left out, and under any other match it means no
// job matches. ok is false when no job can match: then terms is nil and the
// list is empty without a query.
func LabelFilterTerms(names []string, match LabelMatch) (terms []string, ok bool) {
	if match != LabelMatchAny {
		if slices.ContainsFunc(names, func(n string) bool { return !ValidLabelName(n) }) {
			return nil, false
		}
		return names, true
	}
	terms = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !ValidLabelName(n) })
	if len(terms) == 0 && len(names) > 0 {
		return nil, false
	}
	return terms, true
}

// ErrUnknownLabel is matched by [UnknownLabelsError] with errors.Is.
var ErrUnknownLabel = errors.New("store: unknown label")

// ErrTooManyLabels is returned when a write would give a job or a product more
// than [MaxLabelsPerJob] labels.
var ErrTooManyLabels = errors.New("store: too many labels")

// UnknownLabelsError names every requested label name that matches no label,
// in request order, each once ignoring case.
type UnknownLabelsError struct {
	Names []string
}

// Error lists the unknown names.
func (e *UnknownLabelsError) Error() string {
	return "store: unknown label: " + strings.Join(e.Names, ", ")
}

// Is reports whether target is [ErrUnknownLabel].
func (*UnknownLabelsError) Is(target error) bool { return target == ErrUnknownLabel }

// LabelStore persists [Label] rows and each product's default labels.
//
// Label names in a request are matched ignoring case; a name repeated in one
// request (in any case) counts once. Labels returned as a list are ordered by
// name ignoring case, then by ID.
type LabelStore interface {
	// CreateLabel inserts l with a generated ID (unless l.ID is set) and
	// returns it as stored. Returns [ErrConflict] when another label has the
	// same name ignoring case.
	CreateLabel(ctx context.Context, l Label) (Label, error)
	// GetLabel returns the label with the given ID, or [ErrNotFound].
	GetLabel(ctx context.Context, id string) (Label, error)
	// ListLabels returns every label.
	ListLabels(ctx context.Context) ([]Label, error)
	// UpdateLabel sets the name, color and description of the label with
	// l.ID. Returns [ErrNotFound] when there is none, and [ErrConflict] when
	// another label has the new name ignoring case.
	UpdateLabel(ctx context.Context, l Label) (Label, error)
	// DeleteLabel removes the label and every job's and product's link to it.
	// Returns [ErrNotFound] when there is none.
	DeleteLabel(ctx context.Context, id string) error
	// LabelUsage returns, by label ID, how many jobs carry each label and how
	// many product names hold it as a default. Defaults outlive a product's
	// deletion, so Products may count names no product has; the store cannot
	// tell, because it does not see built-in products. A label nothing uses
	// is left out.
	LabelUsage(ctx context.Context) (map[string]LabelUsage, error)
	// ListProductLabels returns the default labels of each named product,
	// keyed by [ProductLabelKey]. A product with none is left out.
	ListProductLabels(ctx context.Context, productNames []string) (map[string][]Label, error)
	// SetProductLabels replaces the default labels of the named product,
	// whether or not a product of that name is stored, and returns them.
	// Returns an [UnknownLabelsError] naming every name that matches no label,
	// or [ErrTooManyLabels] for more than [MaxLabelsPerJob] names; either
	// leaves the defaults unchanged.
	SetProductLabels(ctx context.Context, productName string, names []string) ([]Label, error)
	// SetJobLabels replaces the labels job jobID carries, product defaults
	// included, and returns the job with them. Returns [ErrNotFound] when
	// there is no such job, an [UnknownLabelsError] naming every name that
	// matches no label, or [ErrTooManyLabels] for more than [MaxLabelsPerJob]
	// names; each leaves the job's labels unchanged.
	SetJobLabels(ctx context.Context, jobID string, names []string) (Job, error)
	// ListJobLabels returns the labels each named job carries, keyed by job
	// ID. A job that carries none, or does not exist, is left out.
	ListJobLabels(ctx context.Context, jobIDs []string) (map[string][]Label, error)
}

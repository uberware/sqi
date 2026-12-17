// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/uberware/sqi/internal/store"
)

// compareLabels orders labels by name ignoring ASCII case, then by ID, as
// sqlstore's ORDER BY lower(name), id does.
func compareLabels(a, b store.Label) int {
	if c := strings.Compare(store.ASCIIToLower(a.Name), store.ASCIIToLower(b.Name)); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// labelNameTakenLocked reports whether a label other than id is named name
// ignoring ASCII case. The caller holds s.mu.
func (s *Store) labelNameTakenLocked(name, id string) bool {
	for _, l := range s.labels {
		if l.ID != id && asciiEqFold(l.Name, name) {
			return true
		}
	}
	return false
}

// labelsByIDLocked returns the labels with the given IDs, ordered as
// compareLabels orders them. The caller holds s.mu.
func (s *Store) labelsByIDLocked(ids []string) []store.Label {
	out := make([]store.Label, 0, len(ids))
	for _, id := range ids {
		if l, ok := s.labels[id]; ok {
			out = append(out, l)
		}
	}
	slices.SortFunc(out, compareLabels)
	return out
}

// CreateLabel implements [store.LabelStore].
func (s *Store) CreateLabel(ctx context.Context, l store.Label) (store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Label{}, err
	}
	if l.ID == "" {
		l.ID = uuid.NewString()
	}
	if _, ok := s.labels[l.ID]; ok || s.labelNameTakenLocked(l.Name, "") {
		return store.Label{}, store.ErrConflict
	}
	l.CreatedAt = s.stampLocked()
	l.UpdatedAt = l.CreatedAt
	s.labels[l.ID] = l
	return l, nil
}

// GetLabel implements [store.LabelStore].
func (s *Store) GetLabel(_ context.Context, id string) (store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.labels[id]
	if !ok {
		return store.Label{}, store.ErrNotFound
	}
	return l, nil
}

// ListLabels implements [store.LabelStore].
func (s *Store) ListLabels(_ context.Context) ([]store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.Label, 0, len(s.labels))
	for _, l := range s.labels {
		out = append(out, l)
	}
	slices.SortFunc(out, compareLabels)
	return out, nil
}

// UpdateLabel implements [store.LabelStore].
func (s *Store) UpdateLabel(ctx context.Context, l store.Label) (store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Label{}, err
	}
	existing, ok := s.labels[l.ID]
	if !ok {
		return store.Label{}, store.ErrNotFound
	}
	if s.labelNameTakenLocked(l.Name, l.ID) {
		return store.Label{}, store.ErrConflict
	}
	existing.Name = l.Name
	existing.Color = l.Color
	existing.Description = l.Description
	existing.UpdatedAt = s.stampLocked()
	s.labels[l.ID] = existing
	return existing, nil
}

// DeleteLabel implements [store.LabelStore]. It removes the label's job and
// product links, as the SQL foreign keys cascade.
func (s *Store) DeleteLabel(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}
	if _, ok := s.labels[id]; !ok {
		return store.ErrNotFound
	}
	delete(s.labels, id)
	unlink := func(links map[string][]string) {
		for k, ids := range links {
			ids = slices.DeleteFunc(ids, func(x string) bool { return x == id })
			if len(ids) == 0 {
				delete(links, k)
			} else {
				links[k] = ids
			}
		}
	}
	unlink(s.jobLabels)
	unlink(s.productLabels)
	return nil
}

// LabelUsage implements [store.LabelStore].
func (s *Store) LabelUsage(_ context.Context) (map[string]store.LabelUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]store.LabelUsage{}
	for _, ids := range s.jobLabels {
		for _, id := range ids {
			u := out[id]
			u.Jobs++
			out[id] = u
		}
	}
	for _, ids := range s.productLabels {
		for _, id := range ids {
			u := out[id]
			u.Products++
			out[id] = u
		}
	}
	return out, nil
}

// ListProductLabels implements [store.LabelStore].
func (s *Store) ListProductLabels(_ context.Context, productNames []string) (map[string][]store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]store.Label{}
	for _, n := range productNames {
		key := store.ProductLabelKey(n)
		if ids, ok := s.productLabels[key]; ok {
			out[key] = s.labelsByIDLocked(ids)
		}
	}
	return out, nil
}

// SetProductLabels implements [store.LabelStore].
func (s *Store) SetProductLabels(ctx context.Context, productName string, names []string) ([]store.Label, error) {
	names = store.DedupeLabelNames(names)
	if len(names) > store.MaxLabelsPerJob {
		return nil, store.ErrTooManyLabels
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return nil, err
	}
	labels, unknown := s.resolveLabelNamesLocked(names)
	if len(unknown) > 0 {
		return nil, &store.UnknownLabelsError{Names: unknown}
	}
	key := store.ProductLabelKey(productName)
	if len(labels) == 0 {
		delete(s.productLabels, key)
		return labels, nil
	}
	ids := make([]string, len(labels))
	for i, l := range labels {
		ids[i] = l.ID
	}
	s.productLabels[key] = ids
	return labels, nil
}

// resolveLabelNamesLocked returns the labels names match ignoring ASCII case,
// ordered as compareLabels orders them, and the names that match none, each
// once ignoring case, in request order, as sqlstore's resolveLabelNamesTx
// does. Only a valid label name can match. The caller holds s.mu.
func (s *Store) resolveLabelNamesLocked(names []string) (found []store.Label, unknown []string) {
	for _, n := range store.DedupeLabelNames(names) {
		matched := false
		if store.ValidLabelName(n) {
			for _, l := range s.labels {
				if asciiEqFold(l.Name, n) {
					found = append(found, l)
					matched = true
					break
				}
			}
		}
		if !matched {
			unknown = append(unknown, n)
		}
	}
	slices.SortFunc(found, compareLabels)
	return found, unknown
}

// setJobLabelsLocked replaces the label links of job id with labels. The
// caller holds s.mu.
func (s *Store) setJobLabelsLocked(id string, labels []store.Label) {
	if len(labels) == 0 {
		delete(s.jobLabels, id)
		return
	}
	ids := make([]string, len(labels))
	for i, l := range labels {
		ids[i] = l.ID
	}
	s.jobLabels[id] = ids
}

// jobLabelsLocked returns the labels job id carries, ordered as compareLabels
// orders them, empty but not nil when it carries none. The caller holds s.mu.
func (s *Store) jobLabelsLocked(id string) []store.Label {
	return s.labelsByIDLocked(s.jobLabels[id])
}

// jobCarriesLabelsLocked reports whether job id carries every label in names,
// matched ignoring ASCII case, as sqlstore's ListJobs filter matches. A name
// that is not a valid label name matches no job. The caller holds s.mu.
func (s *Store) jobCarriesLabelsLocked(id string, names []string) bool {
	for _, n := range names {
		if !store.ValidLabelName(n) {
			return false
		}
		carried := false
		for _, lid := range s.jobLabels[id] {
			if asciiEqFold(s.labels[lid].Name, n) {
				carried = true
				break
			}
		}
		if !carried {
			return false
		}
	}
	return true
}

// submissionLabelsLocked is the in-memory counterpart of sqlstore's
// submissionLabelsTx: the labels requested and the default labels of product,
// each once ignoring ASCII case, at most [store.MaxLabelsPerJob] of them, and
// every requested name matching a label. The caller holds s.mu.
func (s *Store) submissionLabelsLocked(requested []string, product string) ([]store.Label, error) {
	requested = store.DedupeLabelNames(requested)
	if len(requested) > store.MaxLabelsPerJob {
		return nil, store.ErrTooManyLabels
	}
	names := slices.Clone(requested)
	if product != "" {
		for _, l := range s.labelsByIDLocked(s.productLabels[store.ProductLabelKey(product)]) {
			names = append(names, l.Name)
		}
		names = store.DedupeLabelNames(names)
	}
	if len(names) > store.MaxLabelsPerJob {
		return nil, store.ErrTooManyLabels
	}
	found, unknown := s.resolveLabelNamesLocked(names)
	if len(unknown) > 0 {
		// Every default names a stored label, so only a requested name can
		// be unknown here.
		return nil, &store.UnknownLabelsError{Names: unknown}
	}
	if found == nil {
		found = []store.Label{}
	}
	return found, nil
}

// SetJobLabels implements [store.LabelStore]. Like SetJobNote it leaves the
// job's UpdatedAt as stored.
func (s *Store) SetJobLabels(ctx context.Context, jobID string, names []string) (store.Job, error) {
	names = store.DedupeLabelNames(names)
	if len(names) > store.MaxLabelsPerJob {
		return store.Job{}, store.ErrTooManyLabels
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Job{}, err
	}
	job, ok := s.jobs[jobID]
	if !ok {
		return store.Job{}, store.ErrNotFound
	}
	labels, unknown := s.resolveLabelNamesLocked(names)
	if len(unknown) > 0 {
		return store.Job{}, &store.UnknownLabelsError{Names: unknown}
	}
	s.setJobLabelsLocked(jobID, labels)
	job.Labels = s.jobLabelsLocked(jobID)
	return job, nil
}

// ListJobLabels implements [store.LabelStore].
func (s *Store) ListJobLabels(_ context.Context, jobIDs []string) (map[string][]store.Label, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]store.Label{}
	for _, id := range jobIDs {
		if ids, ok := s.jobLabels[id]; ok {
			out[id] = s.labelsByIDLocked(ids)
		}
	}
	return out, nil
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"slices"
	"strings"

	"github.com/uberware/sqi/internal/store"
)

// CreateProduct inserts a product. Returns [store.ErrConflict] on duplicate name.
func (s *Store) CreateProduct(ctx context.Context, p store.Product) (store.Product, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Product{}, err
	}
	for _, existing := range s.products {
		if strings.EqualFold(existing.Name, p.Name) {
			return store.Product{}, store.ErrConflict
		}
	}
	p.CreatedAt = s.stampLocked()
	p.UpdatedAt = p.CreatedAt
	s.products[p.ID] = p
	return p, nil
}

// GetProductByName returns the product with the given name, or [store.ErrNotFound].
func (s *Store) GetProductByName(_ context.Context, name string) (store.Product, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.products {
		if strings.EqualFold(p.Name, name) {
			return p, nil
		}
	}
	return store.Product{}, store.ErrNotFound
}

// ListProducts returns all products ordered by name.
func (s *Store) ListProducts(_ context.Context) ([]store.Product, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.Product, 0, len(s.products))
	for _, p := range s.products {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b store.Product) int {
		// products.name is COLLATE NOCASE on SQLite, which folds ASCII letters only.
		return strings.Compare(store.ASCIIToLower(a.Name), store.ASCIIToLower(b.Name))
	})
	return out, nil
}

// UpdateProduct replaces mutable fields of the product with p.Name.
func (s *Store) UpdateProduct(ctx context.Context, p store.Product) (store.Product, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return store.Product{}, err
	}
	for id, existing := range s.products {
		if !strings.EqualFold(existing.Name, p.Name) {
			continue
		}
		// id, created_at and source are server-owned and immutable on update,
		// and the name matched case-insensitively keeps its stored spelling.
		p.ID = existing.ID
		p.Name = existing.Name
		p.CreatedAt = existing.CreatedAt
		p.Source = existing.Source
		s.products[id] = p
		return p, nil
	}
	return store.Product{}, store.ErrNotFound
}

// DeleteProduct removes the product with the given name.
func (s *Store) DeleteProduct(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.fenceLocked(ctx); err != nil {
		return err
	}
	for id, p := range s.products {
		if strings.EqualFold(p.Name, name) {
			delete(s.products, id)
			return nil
		}
	}
	return store.ErrNotFound
}

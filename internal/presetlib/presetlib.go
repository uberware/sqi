// SPDX-License-Identifier: AGPL-3.0-or-later

// Package presetlib is the client for a community preset library: it fetches a
// static JSON index (cached in memory) and, on install, fetches and verifies a
// single preset definition. The configured index URL is the trust boundary; the
// per-entry sha256 is an integrity + update-detection check, not authorship.
package presetlib

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/uberware/sqi/internal/product"
	"github.com/uberware/sqi/internal/store"
)

// DefaultCacheTTL is how long a fetched index is reused before re-fetching.
const DefaultCacheTTL = 5 * time.Minute

// fetchAttempts is how many times a fetch is tried before it gives up on a
// server error or a failed request; defaultRetryDelay is the wait before the
// first retry.
const (
	fetchAttempts     = 3
	defaultRetryDelay = 500 * time.Millisecond
)

// ErrNotConfigured is returned when no library URL is configured.
var ErrNotConfigured = errors.New("presetlib: no preset library configured")

// ErrFingerprintMismatch is returned when a downloaded definition's sha256 does
// not match the fingerprint the index vouched for.
var ErrFingerprintMismatch = errors.New("presetlib: definition fingerprint mismatch")

// IndexEntry is one preset listed in the library index. Definition is a path
// resolved relative to the index URL.
type IndexEntry struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Category    string `json:"category"`
	Version     string `json:"version"`
	Definition  string `json:"definition"`
	Sha256      string `json:"sha256"`
	// MinSqiVersion is the oldest sqi release that can run this version of the
	// preset, as X.Y.Z. Empty means any.
	MinSqiVersion string `json:"min_sqi_version,omitempty"`
}

type indexDoc struct {
	Presets []IndexEntry `json:"presets"`
}

// Service fetches and caches the library index and fetches preset definitions.
type Service struct {
	rawURL string
	client *http.Client
	ttl    time.Duration
	// retryDelay is the wait before the first retry of a fetch; each later
	// retry waits twice as long as the one before.
	retryDelay time.Duration

	// fetches shares one index fetch among the callers waiting on it.
	fetches singleflight.Group

	mu       sync.Mutex
	cached   []IndexEntry
	cachedAt time.Time
}

// New returns a Service for the index at rawURL (empty ⇒ disabled), caching the
// index for ttl.
func New(rawURL string, ttl time.Duration) *Service {
	return &Service{
		rawURL:     rawURL,
		client:     &http.Client{Timeout: 15 * time.Second},
		ttl:        ttl,
		retryDelay: defaultRetryDelay,
	}
}

// Configured reports whether a library URL is set.
func (s *Service) Configured() bool { return s.rawURL != "" }

// FetchIndex returns the parsed index, served from cache within the TTL unless
// forceRefresh is set. Callers that arrive while the index is being fetched
// share that fetch, which can take seconds with retries. The shared fetch runs
// to its end even when the caller that started it stops waiting; each caller
// stops waiting when its own ctx ends.
func (s *Service) FetchIndex(ctx context.Context, forceRefresh bool) ([]IndexEntry, error) {
	if !s.Configured() {
		return nil, ErrNotConfigured
	}
	if !forceRefresh {
		if entries, ok := s.freshIndex(); ok {
			return entries, nil
		}
	}
	fetch := s.fetches.DoChan("index", func() (any, error) {
		// A fetch that ended just before this one began may have filled the
		// cache since freshIndex looked.
		if entries, ok := s.freshIndex(); ok && !forceRefresh {
			return entries, nil
		}
		return s.refreshIndex(context.WithoutCancel(ctx))
	})
	select {
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	case res := <-fetch:
		entries, _ := res.Val.([]IndexEntry) //nolint:errcheck // refreshIndex returns only []IndexEntry
		return entries, res.Err
	}
}

// freshIndex returns the cached index while it is within the TTL.
func (s *Service) freshIndex() ([]IndexEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cached, s.cached != nil && time.Since(s.cachedAt) < s.ttl
}

// refreshIndex fetches and parses the index and caches it. On a failed fetch
// it keeps serving the last good cache, if there is one, with the error.
func (s *Service) refreshIndex(ctx context.Context) ([]IndexEntry, error) {
	body, err := s.get(ctx, s.rawURL)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if s.cached != nil {
			return s.cached, fmt.Errorf("presetlib: refresh failed (serving cached): %w", err)
		}
		return nil, err
	}
	var doc indexDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("presetlib: parse index: %w", err)
	}
	s.cached = doc.Presets
	s.cachedAt = time.Now()
	return s.cached, nil
}

// FetchDefinition downloads the entry's definition (resolved relative to the
// index URL), verifies its sha256, and parses it into a store.Product under
// opts.
//
// opts carries the operator's EXPR limits and this request's wall-clock
// deadline, because both preset routes that call this are reachable from an
// anonymous HTTP request when auth is off. The sha256 pinning bounds what is
// validated (the body is vouched for by the operator's index, not chosen by
// the caller), but not how often, or for how long, this server is asked to
// validate it. See [product.ValidateOptions].
func (s *Service) FetchDefinition(
	ctx context.Context, entry IndexEntry, opts product.ValidateOptions,
) (store.Product, error) {
	if !s.Configured() {
		return store.Product{}, ErrNotConfigured
	}
	defURL, err := s.resolve(entry.Definition)
	if err != nil {
		return store.Product{}, err
	}
	body, err := s.get(ctx, defURL)
	if err != nil {
		return store.Product{}, err
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != entry.Sha256 {
		return store.Product{}, fmt.Errorf("%w: index=%s got=%s", ErrFingerprintMismatch, entry.Sha256, got)
	}
	p, err := product.ParseDefinition(body, opts)
	if err != nil {
		return store.Product{}, fmt.Errorf("presetlib: %w", err)
	}
	return p, nil
}

// resolve turns a relative definition path into an absolute URL against the
// index URL.
func (s *Service) resolve(ref string) (string, error) {
	base, err := url.Parse(s.rawURL)
	if err != nil {
		return "", fmt.Errorf("presetlib: bad index url: %w", err)
	}
	rel, err := url.Parse(ref)
	if err != nil {
		return "", fmt.Errorf("presetlib: bad definition ref %q: %w", ref, err)
	}
	return base.ResolveReference(rel).String(), nil
}

// get fetches u. A server error (5xx), or a request that fails before any
// answer arrives, is tried again, up to fetchAttempts times in all, waiting
// retryDelay and then twice as long before each retry. A client error (4xx),
// an ended ctx and a request that timed out are not retried, so an
// unresponsive library costs an API request one client timeout, not three.
func (s *Service) get(ctx context.Context, u string) ([]byte, error) {
	delay := s.retryDelay
	for attempt := 1; ; attempt++ {
		body, retry, err := s.getOnce(ctx, u)
		if err == nil || !retry || attempt == fetchAttempts {
			return body, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w; stopped retrying: %w", err, context.Cause(ctx))
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// getOnce makes one request for u and reports whether a failure is worth
// another try.
func (s *Service) getOnce(ctx context.Context, u string) (body []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, false, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		netErr, isNet := errors.AsType[net.Error](err)
		timedOut := isNet && netErr.Timeout()
		return nil, ctx.Err() == nil && !timedOut, fmt.Errorf("presetlib: fetch %s: %w", u, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// Read a little of the body so a retry can reuse the connection.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) //nolint:errcheck // best effort; the status is the error
		return nil, resp.StatusCode >= http.StatusInternalServerError,
			fmt.Errorf("presetlib: fetch %s: status %d", u, resp.StatusCode)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, 5<<20)) // 5 MiB cap
	return body, false, err
}

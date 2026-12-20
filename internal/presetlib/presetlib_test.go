// SPDX-License-Identifier: AGPL-3.0-or-later

package presetlib_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/presetlib"
	"github.com/uberware/sqi/internal/product"
)

const validDef = `name: studio/maya
title: Maya
template:
  specificationVersion: jobtemplate-2023-09
  name: Maya
  steps:
    - name: Run
      script:
        actions:
          onRun:
            command: echo
            args: ["hi"]
`

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newLibrary serves an index at /index.json and the definition at /maya.yaml.
// hits counts index requests so we can assert caching.
func newLibrary(t *testing.T, defBody, defSha string) (url string, hits *int64) {
	t.Helper()
	var n int64
	mux := http.NewServeMux()
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&n, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"presets":[{"name":"studio/maya","title":"Maya","category":"Rendering","version":"1.0.0","definition":"maya.yaml","sha256":"` + defSha + `"}]}`)) //nolint:errcheck // response write errors cannot be handled after headers are sent
	})
	mux.HandleFunc("/maya.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(defBody)) //nolint:errcheck // response write errors cannot be handled after headers are sent
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/index.json", &n
}

func TestConfigured(t *testing.T) {
	if presetlib.New("", presetlib.DefaultCacheTTL).Configured() {
		t.Fatal("empty URL should be unconfigured")
	}
	if !presetlib.New("http://x/i.json", presetlib.DefaultCacheTTL).Configured() {
		t.Fatal("non-empty URL should be configured")
	}
}

func TestFetchIndex_CachesUntilTTL(t *testing.T) {
	url, hits := newLibrary(t, validDef, sha256hex(validDef))
	s := presetlib.New(url, time.Hour)
	ctx := context.Background()
	if _, err := s.FetchIndex(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FetchIndex(ctx, false); err != nil {
		t.Fatal(err)
	}
	if *hits != 1 {
		t.Fatalf("expected 1 index fetch (cached), got %d", *hits)
	}
	if _, err := s.FetchIndex(ctx, true); err != nil { // force refresh
		t.Fatal(err)
	}
	if *hits != 2 {
		t.Fatalf("force refresh should re-fetch, got %d hits", *hits)
	}
}

func TestFetchDefinition_VerifiesFingerprint(t *testing.T) {
	sha := sha256hex(validDef)
	url, _ := newLibrary(t, validDef, sha)
	s := presetlib.New(url, time.Hour)
	entries, err := s.FetchIndex(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.FetchDefinition(context.Background(), entries[0], product.ValidateOptions{EnforceLimits: true})
	if err != nil {
		t.Fatalf("valid definition: %v", err)
	}
	if p.Name != "studio/maya" {
		t.Fatalf("parsed wrong product: %+v", p)
	}
}

func TestFetchDefinition_FingerprintMismatch(t *testing.T) {
	url, _ := newLibrary(t, validDef, sha256hex("something-else"))
	s := presetlib.New(url, time.Hour)
	entries, err := s.FetchIndex(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.FetchDefinition(context.Background(), entries[0], product.ValidateOptions{EnforceLimits: true})
	if !errors.Is(err, presetlib.ErrFingerprintMismatch) {
		t.Fatalf("want ErrFingerprintMismatch, got %v", err)
	}
}

func TestFetchIndex_NotConfigured(t *testing.T) {
	_, err := presetlib.New("", time.Hour).FetchIndex(context.Background(), false)
	if !errors.Is(err, presetlib.ErrNotConfigured) {
		t.Fatalf("want ErrNotConfigured, got %v", err)
	}
}

func TestFetchIndex_StaleCache_OnFailedRefresh(t *testing.T) {
	sha := sha256hex(validDef)
	indexBody := `{"presets":[{"name":"studio/maya","title":"Maya","category":"Rendering","version":"1.0.0","definition":"maya.yaml","sha256":"` + sha + `"}]}`

	var fail atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/index.json", func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(indexBody)) //nolint:errcheck // response write errors cannot be handled after headers are sent
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	s := presetlib.New(srv.URL+"/index.json", time.Hour)
	s.SetRetryDelay(time.Millisecond)
	ctx := context.Background()

	// Populate the cache with a successful fetch.
	entries, err := s.FetchIndex(ctx, false)
	if err != nil {
		t.Fatalf("initial fetch: %v", err)
	}

	// Make the server start returning failures.
	fail.Store(true)

	// Force refresh — refresh fails; service should return the stale cache plus a non-nil error.
	got, refreshErr := s.FetchIndex(ctx, true)
	if refreshErr == nil {
		t.Fatal("expected non-nil error on failed refresh")
	}
	if len(got) != len(entries) {
		t.Fatalf("expected %d stale cached entries, got %d", len(entries), len(got))
	}
	if len(got) > 0 && got[0].Name != entries[0].Name {
		t.Fatalf("stale cache entry mismatch: want %q, got %q", entries[0].Name, got[0].Name)
	}
}

// IndexEntry carries no readme. The readme reaches PresetDetail from the
// fetched definition, not from the index: presetDetailResponse is built from
// def, and only entry.Name and the install status come from the index.
// Description is in the index because the preset list page searches it; the
// readme is not searched, so putting it in the index would grow every
// client's cached index for nothing and change the remote index format.
//
// Adding a Readme field to IndexEntry therefore fails this test.
func TestIndexEntry_HasNoReadmeField(t *testing.T) {
	t.Parallel()
	if _, ok := reflect.TypeFor[presetlib.IndexEntry]().FieldByName("Readme"); ok {
		t.Fatal("IndexEntry gained a Readme field; read this test's comment before removing it")
	}
}

// flakyServer answers the first failures requests with status and then serves
// body. It returns the URL and the count of requests.
func flakyServer(t *testing.T, status, failures int, body string) (url string, hits *atomic.Int64) {
	t.Helper()
	hits = new(atomic.Int64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) <= int64(failures) {
			w.WriteHeader(status)
			return
		}
		_, _ = w.Write([]byte(body)) //nolint:errcheck // response write errors cannot be handled after headers are sent
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/", hits
}

// A server error is retried, up to three tries in all; a client error is not.
// The published library is served by GitHub Pages, which can answer with a 503.
func TestFetch_RetriesServerErrors(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		failures int
		wantErr  bool
		wantHits int64
	}{
		{"two 503s, then the definition", http.StatusServiceUnavailable, 2, false, 3},
		{"502s throughout", http.StatusBadGateway, 100, true, 3},
		{"a 404", http.StatusNotFound, 100, true, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, hits := flakyServer(t, tc.status, tc.failures, validDef)
			s := presetlib.New(u, time.Hour)
			s.SetRetryDelay(time.Millisecond)
			entry := presetlib.IndexEntry{Name: "studio/maya", Definition: u, Sha256: sha256hex(validDef)}
			_, err := s.FetchDefinition(context.Background(), entry, product.ValidateOptions{EnforceLimits: true})
			if (err != nil) != tc.wantErr {
				t.Fatalf("FetchDefinition error = %v, want error: %v", err, tc.wantErr)
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Errorf("requests = %d, want %d", got, tc.wantHits)
			}
		})
	}
}

// A request that timed out is not retried: it would triple the client's
// timeout on a call an API request waits for.
func TestFetchIndex_DoesNotRetryATimedOutRequest(t *testing.T) {
	var hits atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	s := presetlib.New(srv.URL+"/index.json", time.Hour)
	s.SetRetryDelay(time.Millisecond)
	s.SetClientTimeout(50 * time.Millisecond)
	if _, err := s.FetchIndex(context.Background(), false); err == nil {
		t.Fatal("FetchIndex: want an error")
	}
	if got := hits.Load(); got != 1 {
		t.Errorf("requests = %d, want 1", got)
	}
}

// A retry wait ends when the request's context does.
func TestFetchDefinition_RetryWaitEndsWithTheContext(t *testing.T) {
	u, _ := flakyServer(t, http.StatusServiceUnavailable, 100, "")
	s := presetlib.New(u, time.Hour)
	s.SetRetryDelay(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	entry := presetlib.IndexEntry{Name: "studio/maya", Definition: u}
	_, err := s.FetchDefinition(ctx, entry, product.ValidateOptions{EnforceLimits: true})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FetchDefinition error = %v, want one wrapping context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("FetchDefinition took %v after its context ended", took)
	}
}

// Callers that arrive while the index is being fetched share that fetch, so on
// a failing library they do not each wait out a full round of retries in turn.
func TestFetchIndex_ConcurrentCallersShareOneFetch(t *testing.T) {
	u, hits := flakyServer(t, http.StatusServiceUnavailable, 100, "")
	s := presetlib.New(u, time.Hour)
	s.SetRetryDelay(100 * time.Millisecond)
	errs := make(chan error, 2)
	go func() { _, err := s.FetchIndex(context.Background(), false); errs <- err }()
	for hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	go func() { _, err := s.FetchIndex(context.Background(), false); errs <- err }()
	for range 2 {
		if err := <-errs; err == nil {
			t.Error("FetchIndex: want an error")
		}
	}
	if got := hits.Load(); got != 3 {
		t.Errorf("requests = %d, want 3 (one fetch of three tries, shared)", got)
	}
}

// The shared fetch does not end when the caller that started it hangs up: a
// caller that joined it still gets the index, and the cache is filled.
func TestFetchIndex_SharedFetchOutlivesTheFirstCaller(t *testing.T) {
	index := `{"presets":[{"name":"studio/maya","definition":"maya.yaml"}]}`
	u, hits := flakyServer(t, http.StatusServiceUnavailable, 1, index)
	s := presetlib.New(u, time.Hour)
	s.SetRetryDelay(100 * time.Millisecond)

	ctxA, cancelA := context.WithCancel(context.Background())
	errA := make(chan error, 1)
	go func() { _, err := s.FetchIndex(ctxA, false); errA <- err }()
	for hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	type result struct {
		entries []presetlib.IndexEntry
		err     error
	}
	resB := make(chan result, 1)
	go func() { e, err := s.FetchIndex(context.Background(), false); resB <- result{e, err} }()
	time.Sleep(20 * time.Millisecond) // let B join the fetch A started
	cancelA()

	if err := <-errA; !errors.Is(err, context.Canceled) {
		t.Errorf("first caller's error = %v, want context.Canceled", err)
	}
	b := <-resB
	if b.err != nil || len(b.entries) != 1 {
		t.Fatalf("second caller = %v, %v; want the index", b.entries, b.err)
	}
	if _, err := s.FetchIndex(context.Background(), false); err != nil {
		t.Fatalf("cached FetchIndex: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("requests = %d, want 2 (a 503, then the index; then the cache)", got)
	}
}

// A connection that cannot be made is retried like a server error.
func TestFetchIndex_RetriesAFailedConnection(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL + "/index.json"
	srv.Close() // nothing listens there now, so each try is refused
	s := presetlib.New(u, time.Hour)
	s.SetRetryDelay(50 * time.Millisecond)
	start := time.Now()
	if _, err := s.FetchIndex(context.Background(), false); err == nil {
		t.Fatal("FetchIndex: want an error")
	}
	// Two retry waits, 50 ms then 100 ms: a call with no retry returns at once.
	if took := time.Since(start); took < 150*time.Millisecond {
		t.Errorf("FetchIndex returned after %v, want at least the two retry waits (150ms)", took)
	}
}

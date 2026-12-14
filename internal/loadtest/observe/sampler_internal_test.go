// SPDX-License-Identifier: AGPL-3.0-or-later

package observe

import (
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/loadtest/client"
	"github.com/uberware/sqi/internal/loadtest/measure"
	"github.com/uberware/sqi/internal/loadtest/target"
	"github.com/uberware/sqi/internal/testport"
)

// noDataDir is a target that exposes no data directory; the sampler asks it
// nothing else.
type noDataDir struct{ target.Target }

func (noDataDir) DataDir() string { return "" }

// TestSampler_ReadsGeneratorBeforeSlowCalls checks that the generator's clock
// is read before the sample's network calls, so a slow scrape cannot stretch
// the interval a CPU rate is divided by.
func TestSampler_ReadsGeneratorBeforeSlowCalls(t *testing.T) {
	body := loadCapture(t)
	var scrapes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		scrapes.Add(1)
		time.Sleep(60 * time.Millisecond)
		if _, err := w.Write([]byte(body)); err != nil {
			return
		}
	}))
	defer srv.Close()

	// Nothing listens on a port testport reserves for this test.
	dead := net.JoinHostPort("127.0.0.1", strconv.Itoa(testport.Free(t, 1)[0]))

	rec := measure.NewRecorder()
	o := New(noDataDir{}, rec, Config{}, nil)
	gen := newGenSampler(t.Context(), rec, o.health, lagPeriod)
	defer gen.stop()
	var scrapesAtRead []int32
	gen.now = func() time.Time {
		scrapesAtRead = append(scrapesAtRead, scrapes.Load())
		return time.Now()
	}
	s := &sampler{
		o:      o,
		scrape: scraper{c: client.New(srv.URL, client.WithHTTPClient(srv.Client())), timeout: 5 * time.Second},
		state:  newScrapeState(nil),
		js:     &jsReader{url: "nats://" + dead},
		gen:    gen,
	}
	s.sample(t.Context(), "periodic")
	s.sample(t.Context(), "periodic")

	if want := []int32{0, 1}; !slices.Equal(scrapesAtRead, want) {
		t.Fatalf("scrapes completed when the generator was read = %v, want %v (read first in each sample)", scrapesAtRead, want)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build windows

package containers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// A daemon address as `docker context inspect` prints it on Windows.
func TestMemory_OverANamedPipe(t *testing.T) {
	name := fmt.Sprintf("sqi-containers-%d", os.Getpid())
	l, err := winio.ListenPipe(`\\.\pipe\`+name, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           &daemon{stats: map[string]string{idA: `{"commitbytes":77}`}},
		ReadHeaderTimeout: 5 * time.Second,
	}
	go srv.Serve(l) //nolint:errcheck // ends when the test closes it
	t.Cleanup(func() { srv.Close() })

	dir := t.TempDir()
	write(t, dir, "sqi-container.cid", idA)
	r := newClient(slog.New(slog.DiscardHandler), func(context.Context) (dialFunc, error) {
		return dialerFor("npipe:////./pipe/" + name)
	})
	if got := r.Measure(dir)(context.Background()); got != 77 {
		t.Errorf("Memory = %d, want 77", got)
	}
}

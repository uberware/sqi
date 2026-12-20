// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/uberware/sqi/internal/store"
)

// TestStoreWrites_RunTheAutomaticCheckpoint pins that a store write lets
// SQLite's automatic checkpoint run. SQLite runs it, once the WAL holds 1,000
// pages, only when a committing statement steps to its end; a single-statement
// write with RETURNING read by its first row alone commits without it, and
// then only the periodic checkpoint folds the WAL back. CreateFarm is such a
// write. With the checkpoint running, the WAL file stays near 1,000 pages
// (about 4 MiB); without it, these writes grow it past 40 MiB.
func TestStoreWrites_RunTheAutomaticCheckpoint(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/test.db"
	st, err := Open(ctx, path, DefaultOptions())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	pad := strings.Repeat("x", 3000)
	for i := range 1500 {
		id := "farm-" + strconv.Itoa(i)
		if _, err := st.CreateFarm(ctx, store.Farm{ID: id, Name: id + pad}); err != nil {
			t.Fatalf("CreateFarm %d: %v", i, err)
		}
	}
	if got := walSize(t, path); got > 8<<20 {
		t.Errorf("WAL file is %d bytes after 1,500 writes; want under 8 MiB, which the automatic checkpoint keeps it to", got)
	}
}

// SPDX-License-Identifier: AGPL-3.0-or-later

package sqlite

import (
	"context"
	"testing"
)

// TestOpen_WritePragmasOnAReplacedConnection pins that the write pool's
// per-connection pragmas are DSN parameters, which the driver applies to every
// connection it opens: database/sql replaces a connection it drops (after a
// driver.ErrBadConn, or past an idle limit), and a PRAGMA run once after
// sql.Open would leave the replacement without foreign keys, busy timeout or
// WAL size limit.
func TestOpen_WritePragmasOnAReplacedConnection(t *testing.T) {
	ctx := context.Background()
	opts := DefaultOptions()
	opts.WALSizeLimit = 64 << 10
	st, err := Open(ctx, t.TempDir()+"/test.db", opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// With no idle connection kept, each query below runs on a connection
	// opened for it, never the one Open configured.
	st.db.SetMaxIdleConns(0)
	for _, tc := range []struct {
		pragma string
		want   int64
	}{
		{"foreign_keys", 1},
		{"busy_timeout", busyTimeoutMS},
		{"journal_size_limit", opts.WALSizeLimit},
	} {
		var got int64
		if err := st.db.QueryRowContext(ctx, "PRAGMA "+tc.pragma).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", tc.pragma, err)
		}
		if got != tc.want {
			t.Errorf("a new write connection has %s = %d, want %d", tc.pragma, got, tc.want)
		}
	}
}

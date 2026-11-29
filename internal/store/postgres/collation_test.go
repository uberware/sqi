// SPDX-License-Identifier: AGPL-3.0-or-later

package postgres_test

import (
	"testing"

	"github.com/uberware/sqi/internal/store/storetest"
)

// TestSchema_EveryTextColumnIsCollateC pins the rule docs/architecture.md
// states for the PostgreSQL schema: every text column is TEXT COLLATE "C".
// Without it a column takes the database's default collation, so on a
// database created with a locale (the postgres images default to en_US.utf8)
// ILIKE search folds non-ASCII case and ORDER BY sorts by locale, while SQLite
// and the fake fold ASCII only and sort by byte. TestSchemaParity compares
// types, not collations, so it cannot see the difference.
func TestSchema_EveryTextColumnIsCollateC(t *testing.T) {
	db := openRaw(t, storetest.PostgresDSN(t))
	rows, err := db.QueryContext(t.Context(), `
SELECT table_name, column_name, COALESCE(collation_name, '(database default)')
FROM information_schema.columns
WHERE table_schema = current_schema()
  AND data_type IN ('text', 'character varying', 'character')
  AND collation_name IS DISTINCT FROM 'C'
ORDER BY table_name, column_name`)
	if err != nil {
		t.Fatalf("query columns: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, column, collation string
		if err := rows.Scan(&table, &column, &collation); err != nil {
			t.Fatalf("scan: %v", err)
		}
		t.Errorf("%s.%s has collation %s, want TEXT COLLATE \"C\"", table, column, collation)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
}

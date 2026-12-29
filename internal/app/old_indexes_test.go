package app

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// There are three kinds of SQLite database: one from v0.4.1 keeps the indexes that it has and
// this version needs no more, one from a beta keeps what that left of them, and a new one
// never gets any. In each the indexes are in order: nothing is missing, now or at the next
// start, and what stays, stays.
func TestOldIndexesStayWhereTheyAreAndNowhereElse(t *testing.T) {
	old := func(db *sql.DB) (names []string) {
		t.Helper()
		rows, err := db.QueryContext(t.Context(), `SELECT name FROM sqlite_schema WHERE type='index' AND sql IS NOT NULL ORDER BY name`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			if store.IndexRetired(store.SQLite, name) {
				names = append(names, name)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return names
	}
	for name, c := range map[string]struct {
		dir   func() string
		least int
	}{
		"from v0.4.1": {func() string { return releaseDatabase(t, "v0.4.1") }, 50},
		"from a beta": {func() string { return beta7Library(t, 1) }, 0},
		"new":         {t.TempDir, 0},
	} {
		t.Run(name, func(t *testing.T) {
			dir := c.dir()
			raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ether.db"))
			if err != nil {
				t.Fatal(err)
			}
			before := old(raw)
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			if len(before) < c.least || name == "new" && len(before) != 0 {
				t.Fatalf("it begins with %d old indexes", len(before))
			}
			for start := range 2 {
				db := openAsServer(t, dir)
				if err := store.FinishUpgradeSnapshot(t.Context(), db); err != nil {
					t.Fatal(err)
				}
				if err := store.FinishOnlineUpgrade(t.Context(), db); err != nil {
					t.Fatal(err)
				}
				if built, err := store.RepairMissingIndexes(t.Context(), db, quietLog()); err != nil || built != 0 {
					t.Errorf("start %d: %d indexes were missing, %v", start+1, built, err)
				}
				after := old(db)
				for _, index := range before {
					if !slices.Contains(after, index) {
						t.Errorf("start %d: %s is gone", start+1, index)
					}
				}
				for _, index := range after {
					if !slices.Contains(before, index) {
						t.Errorf("start %d: %s was built", start+1, index)
					}
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("%d old indexes", len(before))
		})
	}
}

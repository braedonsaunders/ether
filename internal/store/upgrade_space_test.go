package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteUpgradeSpaceAccountsForReceiptsAndReusablePages(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `
CREATE TABLE schema_migrations(component TEXT,version INTEGER,PRIMARY KEY(component,version));
CREATE TABLE catalog_titles(key INTEGER PRIMARY KEY);
INSERT INTO catalog_titles VALUES(1),(2),(3),(4),(5);
CREATE TABLE catalog_search_postings(gram TEXT,key INTEGER,PRIMARY KEY(gram,key));
INSERT INTO catalog_search_postings(rowid,gram,key) VALUES(9,'a',1),(12,'b',2);
CREATE TABLE retired_pages AS SELECT randomblob(8192) AS body;
DROP TABLE retired_pages;`); err != nil {
		t.Fatal(err)
	}
	var reusable int64
	if err := db.QueryRowContext(ctx, `SELECT freelist_count*page_size FROM pragma_freelist_count(),pragma_page_size()`).Scan(&reusable); err != nil || reusable == 0 || reusable >= 5*3500+400 {
		t.Fatalf("fixture must have reusable pages: %d, %v", reusable, err)
	}
	want := sqliteUpgradeSpace{main: 5*3500 + 400 - reusable, side: 5 * 2500, temporary: 5 * 1500}
	if got, err := estimateSQLiteUpgradeSpace(ctx, db); err != nil || got != want {
		t.Fatalf("older shape: got %+v want %+v, %v", got, want, err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO schema_migrations VALUES('catalog_stored_search_lexicon',1),('catalog_plex_client_cover',2);
DROP TABLE catalog_search_postings;
CREATE TABLE catalog_search_postings(gram TEXT,key INTEGER,PRIMARY KEY(gram,key)) WITHOUT ROWID;`); err != nil {
		t.Fatal(err)
	}
	if got, err := estimateSQLiteUpgradeSpace(ctx, db); err != nil || got != (sqliteUpgradeSpace{}) {
		t.Fatalf("completed work needed space: %+v, %v", got, err)
	}
}

func TestUpgradeDiskReserveUsesActualVolumes(t *testing.T) {
	root := t.TempDir()
	dbDir, tmpDir := filepath.Join(root, "database"), filepath.Join(root, "sort")
	const main, side, sort = int64(1000), int64(1500), int64(500)
	space := sqliteUpgradeSpace{main: main, side: side, temporary: sort}
	for _, tc := range []struct {
		name                   string
		shared                 bool
		copyOnTemporary        bool
		identityErr            error
		freeDB, freeTemp, want int64
		short                  string
	}{
		{name: "same-volume exact fit", shared: true, freeDB: main + side + sort, want: main + side + sort},
		{name: "same-volume byte short", shared: true, freeDB: main + side + sort - 1, short: "database volume"},
		{name: "distinct sort volume", freeDB: main + side, freeTemp: sort, want: main + side},
		{name: "copy and sorter share a separate volume", copyOnTemporary: true, freeDB: main + side, freeTemp: sort, want: sort},
		{name: "distinct sort volume short", freeDB: main + side, freeTemp: sort - 1, short: "temporary volume"},
		{name: "unproven separation", identityErr: errors.New("identity unavailable"), freeDB: main + side, short: "database volume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := func(path string) (int64, int64, error) {
				switch path {
				case dbDir:
					return 100_000, tc.freeDB, nil
				case tmpDir:
					return 100_000, tc.freeTemp, nil
				default:
					t.Fatalf("unexpected volume: %q", path)
					return 0, 0, nil
				}
			}
			databasePath := filepath.Join(dbDir, "ether.db")
			snapshotPath := databasePath
			if tc.copyOnTemporary {
				snapshotPath = filepath.Join(tmpDir, "ether.db")
			}
			got, err := upgradeDiskReserve(databasePath, snapshotPath, space, usage,
				func(a, b string) (bool, error) { return tc.shared, tc.identityErr },
				func(string) (string, error) { return tmpDir, nil })
			if tc.short != "" {
				if err == nil || !strings.Contains(err.Error(), tc.short) {
					t.Fatalf("expected %s shortage, got %d, %v", tc.short, got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("reserve: got %d want %d, %v", got, tc.want, err)
			}
		})
	}
}

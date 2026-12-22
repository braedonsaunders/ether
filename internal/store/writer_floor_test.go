package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWriterFloorIsAppliedAndCheckedBeforeMigrations(t *testing.T) {
	for _, d := range []Dialect{SQLite, Postgres} {
		t.Run(d.String(), func(t *testing.T) {
			ctx := t.Context()
			opts := Options{}
			if d == Postgres {
				var ok bool
				opts.URL, ok = NewTestPostgresTarget(t)
				if !ok {
					t.Skip(TestPostgresEnv + " is not set")
				}
			} else {
				opts.DataDir = t.TempDir()
			}
			open := func() *sql.DB {
				t.Helper()
				db, _, err := OpenWith(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				return db
			}
			db := open()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			closeDB := func() {
				t.Helper()
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			defer func() { db.Close() }()
			// A database created before the floor contains no receipt.
			// Rolling nodes need no compatibility wait for this receipt.
			exec("DELETE FROM schema_migrations WHERE component=?", baselineWriterFloor)
			closeDB()
			opts.MigrationGate = func(context.Context, Querier, []string) error {
				return errors.New("the compatibility receipt must not defer a rolling startup")
			}
			db = open()
			var version int
			if err := db.QueryRowContext(ctx, `SELECT version FROM schema_migrations WHERE component=?`, baselineWriterFloor).Scan(&version); err != nil || version != 1 {
				t.Fatalf("writer floor = %d: %v", version, err)
			}
			// Simulate a future incompatible migration, and also leave a
			// pending migration this binary would otherwise write.
			const future = "v9999.0.0"
			exec("INSERT INTO schema_migrations(component, version) VALUES (?, 1)", writerFloorPrefix+future)
			exec("DELETE FROM schema_migrations WHERE component='storetest' AND version=2")
			exec("ALTER TABLE storetest_links DROP COLUMN created")
			closeDB()
			opts.MigrationGate = nil
			opened, _, err := OpenWith(ctx, opts)
			if opened != nil {
				opened.Close()
			}
			if !errors.Is(err, ErrWriterVersion) || !strings.Contains(err.Error(), future) {
				t.Fatalf("older writer got %v", err)
			}
			var probe *sql.DB
			if d == Postgres {
				probe, err = OpenPostgresMonitor(opts.URL)
			} else {
				path := filepath.Join(opts.DataDir, "ether.db")
				if _, err := os.Stat(path + PreMigrateSuffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("incompatible open made a snapshot: %v", err)
				}
				probe, err = OpenSQLiteReader(path, 1)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			rows, err := probe.QueryContext(ctx, "SELECT * FROM storetest_links LIMIT 0")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			columns, err := rows.Columns()
			if err != nil || slices.Contains(columns, "created") {
				t.Fatalf("incompatible open ran a pending migration: columns=%v err=%v", columns, err)
			}
		})
	}
}

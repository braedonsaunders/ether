package app

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresTransferInventory(t *testing.T) {
	if os.Getenv(store.TestPostgresEnv) == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	db := store.OpenTest(t)
	assertPostgresTransferInventory(t, db, "")
}

func TestPostgresTransferRequiresUnchangedSeedRows(t *testing.T) {
	ctx := t.Context()
	targetURL := moveTarget(t)
	dst, _, err := store.OpenWith(ctx, store.Options{URL: targetURL, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if empty, err := store.EmptyEtherSchema(ctx, dst); err != nil || !empty {
		t.Fatalf("newly migrated target: empty=%t err=%v", empty, err)
	}
	if err := clusterconfig.CheckDestination(ctx, targetURL); err != nil {
		t.Fatalf("setup rejected a newly migrated target: %v", err)
	}
	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, dst, &dump); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ExecContext(ctx, `UPDATE backup_settings SET retain=31 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if empty, err := store.EmptyEtherSchema(ctx, dst); err != nil || empty {
		t.Fatalf("target with changed retention: empty=%t err=%v", empty, err)
	}
	if err := clusterconfig.CheckDestination(ctx, targetURL); err == nil {
		t.Fatal("setup accepted a target with changed retention")
	}
	assertTargetUntouched := func() {
		t.Helper()
		var retain int
		var marked bool
		if err := dst.QueryRowContext(ctx, `SELECT retain,to_regclass(quote_ident(current_schema())||
			'.logical_restore_state') IS NOT NULL FROM backup_settings WHERE id=1`).Scan(&retain, &marked); err != nil {
			t.Fatal(err)
		}
		if retain != 31 || marked {
			t.Fatalf("target changed: retain=%d restore table=%t", retain, marked)
		}
	}
	if err := store.ImportLogical(ctx, dst, bytes.NewReader(dump.Bytes())); !errors.Is(err, store.ErrNotEmpty) || !strings.Contains(err.Error(), "backup_settings") {
		t.Fatalf("restore with changed retention: %v", err)
	}
	assertTargetUntouched()
	src, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	move, err := store.OpenOnlineMove(ctx, store.OnlineMoveOptions{Source: src, TargetURL: targetURL})
	if move != nil {
		move.Close()
	}
	if !errors.Is(err, store.ErrNotEmpty) || !strings.Contains(err.Error(), "backup_settings") {
		t.Fatalf("move with changed retention: %v", err)
	}
	assertTargetUntouched()
}

func TestPostgresTransferInventoryFrom041(t *testing.T) {
	targetURL := moveTarget(t)
	old := openPostgresURL(t, targetURL)
	defer old.Close()
	dump, err := os.ReadFile(filepath.Join("testdata", "release-postgres", "v0.4.1.sql"))
	if err != nil {
		t.Fatal(err)
	}
	seedInTx(t, old, func(q sqlQuery) {
		if _, err := q.ExecContext(t.Context(), string(dump)); err != nil {
			t.Fatal(err)
		}
	})
	if empty, err := store.EmptyEtherSchema(t.Context(), old); err != nil || !empty {
		t.Fatalf("pristine 0.4.1 target: empty=%t err=%v", empty, err)
	}
	db, _, err := store.OpenWith(t.Context(), store.Options{URL: targetURL, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The shipped stats/33 populated the labels eagerly and installed
	// triggers without the watermark table that newer installations use.
	assertPostgresTransferInventory(t, db, "stats_history_labels_fill")
}

func assertPostgresTransferInventory(t *testing.T, db *sql.DB, legacyAbsent string) {
	t.Helper()
	for _, tc := range []struct {
		want, query string
	}{
		{store.PostgresTransferTableCatalog, `SELECT relname FROM pg_class WHERE relnamespace=current_schema()::regnamespace AND relkind='r'
			AND relname NOT IN ('logical_restore_state','logical_restore_indexes','logical_import_receipts')`},
		{store.PostgresTransferTriggerCatalog, `SELECT c.relname||':'||t.tgname FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
			WHERE c.relnamespace=current_schema()::regnamespace AND NOT t.tgisinternal`},
	} {
		rows, err := db.QueryContext(t.Context(), tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			got = append(got, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		want := strings.Fields(tc.want)
		want = slices.DeleteFunc(want, func(name string) bool { return name == legacyAbsent })
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Fatalf("PostgreSQL transfer ownership differs from installed schema\nmissing: %v\nextra: %v",
				transferCatalogDifference(want, got), transferCatalogDifference(got, want))
		}
		t.Logf("matched %d PostgreSQL objects", len(want))
	}
}

func transferCatalogDifference(all, allowed []string) []string {
	var extra []string
	for _, name := range all {
		if _, ok := slices.BinarySearch(allowed, name); !ok {
			extra = append(extra, name)
		}
	}
	return extra
}

func TestPostgresMoveKeepsSharedSchemaObjects(t *testing.T) {
	ctx := t.Context()
	targetURL, siblingURL := moveTarget(t), moveTarget(t)
	target, sibling := openPostgresURL(t, targetURL), openPostgresURL(t, siblingURL)
	defer target.Close()
	defer sibling.Close()
	exec := func(db *sql.DB, sql string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	row := func(db *sql.DB, table string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, "SELECT id FROM "+table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d: %v", table, got, want, err)
		}
	}
	var targetSchema, siblingSchema string
	for db, into := range map[*sql.DB]*string{target: &targetSchema, sibling: &siblingSchema} {
		if err := db.QueryRowContext(ctx, "SELECT current_schema()").Scan(into); err != nil {
			t.Fatal(err)
		}
	}
	qualifiedExtension := fmt.Sprintf("%s.extension_catalogue", targetSchema)
	exec(sibling, `CREATE TABLE invites_links (id int PRIMARY KEY); INSERT INTO invites_links VALUES (41)`)
	exec(target, `CREATE TABLE invites_links (id int PRIMARY KEY); INSERT INTO invites_links VALUES (42);
		CREATE TABLE external_notes (id int PRIMARY KEY); INSERT INTO external_notes VALUES (43);
		CREATE TABLE extension_catalogue (id int PRIMARY KEY); INSERT INTO extension_catalogue VALUES (44)`)
	exec(target, "ALTER EXTENSION pg_trgm ADD TABLE "+qualifiedExtension)
	defer exec(target, "ALTER EXTENSION pg_trgm DROP TABLE "+qualifiedExtension)
	dsn, err := url.Parse(targetURL)
	if err != nil {
		t.Fatal(err)
	}
	params := dsn.Query()
	params.Set("search_path", params.Get("search_path")+","+siblingSchema)
	dsn.RawQuery = params.Encode()
	source, _, err := store.OpenWith(ctx, store.Options{DataDir: t.TempDir(), Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	opts := store.OnlineMoveOptions{Source: source, TargetURL: dsn.String(), Logger: quietLog()}
	move, err := store.OpenOnlineMove(ctx, opts)
	if move != nil {
		move.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "invites_links") || !strings.Contains(err.Error(), "pending Ether migration") {
		t.Fatalf("migration should refuse the same-schema name collision: %v", err)
	}
	row(target, "invites_links", 42)
	exec(target, "DROP TABLE invites_links")
	if err := clusterconfig.CheckDestination(ctx, dsn.String()); err != nil {
		t.Fatalf("setup refused the shared destination before Ether created any tables: %v", err)
	}
	move, err = store.OpenOnlineMove(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer move.Close()
	if err := move.Run(ctx); err != nil {
		t.Fatal(err)
	}
	// Once this migration has run, an independently created retired
	// name does not participate in the transfer or its reset.
	exec(target, `CREATE TABLE invites_links (id int PRIMARY KEY); INSERT INTO invites_links VALUES (45)`)
	if err := move.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	row(sibling, "invites_links", 41)
	row(target, "invites_links", 45)
	row(target, "external_notes", 43)
	row(target, "extension_catalogue", 44)
}

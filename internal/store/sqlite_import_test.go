package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"
)

func TestSQLiteImportPolicy(t *testing.T) {
	for _, tc := range []struct {
		action                     int32
		object, argument, database string
		allowed                    bool
	}{
		{sqlite3.SQLITE_READ, "items", "name", "main", true},
		{sqlite3.SQLITE_INSERT, "items", "", "main", true},
		{sqlite3.SQLITE_UPDATE, "items", "name", "main", true},
		{sqlite3.SQLITE_DELETE, "items", "", "main", true},
		{sqlite3.SQLITE_FUNCTION, "", "coalesce", "", true},
		{sqlite3.SQLITE_FUNCTION, "", "writefile", "", false},
		{sqlite3.SQLITE_FUNCTION, "", "readfile", "", false},
		{sqlite3.SQLITE_FUNCTION, "", "load_extension", "", false},
		{sqlite3.SQLITE_ATTACH, "", "", "", false},
		{sqlite3.SQLITE_DETACH, "", "", "", false},
		{sqlite3.SQLITE_PRAGMA, "temp_store", "", "", false},
		{sqlite3.SQLITE_SAVEPOINT, "BEGIN", "fixture", "", false},
		{sqlite3.SQLITE_CREATE_VTABLE, "items", "", "main", false},
		{sqlite3.SQLITE_CREATE_TEMP_TABLE, "items", "", "temp", false},
		{sqlite3.SQLITE_UPDATE, "sqlite_schema", "sql", "main", false},
		{sqlite3.SQLITE_READ, "items", "name", "temp", false},
		{sqlite3.SQLITE_READ, "items", "name", "other", false},
	} {
		got := sqliteImportPolicy(tc.action, tc.object, tc.argument, tc.database)
		if tc.allowed && got != sqlite3.SQLITE_OK || !tc.allowed && got != sqlite3.SQLITE_DENY {
			t.Errorf("action %d on %q (%q, %q) returned %d", tc.action, tc.object, tc.argument, tc.database, got)
		}
	}
}

func TestSQLiteDataImportUsesNativePolicy(t *testing.T) {
	ctx := t.Context()
	const schema = `CREATE TABLE items (name TEXT);`
	const importItems = `
		BEGIN;
		INSERT INTO items VALUES ('a label with SQL punctuation');
		UPDATE items SET name = upper(name);
		COMMIT;
	`
	err := WithSQLiteDataImport(ctx, schema, []string{importItems}, func(conn *sql.Conn) error {
		var name string
		if err := conn.QueryRowContext(ctx, "SELECT name FROM items").Scan(&name); err != nil {
			return err
		}
		if name != "A LABEL WITH SQL PUNCTUATION" {
			t.Fatalf("imported name %q", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A later statement in a batch still receives authorization.
	err = WithSQLiteDataImport(ctx, schema, []string{importItems + "CREATE TABLE spare (name TEXT)"}, func(*sql.Conn) error {
		t.Fatal("read ran after import exceeded its schema permissions")
		return nil
	})
	if err == nil {
		t.Fatal("import changed the schema")
	}
}

func TestSQLiteDataImportHasAnAggregateInstructionBudget(t *testing.T) {
	ctx := t.Context()
	const schema = `CREATE TABLE items (name TEXT);`
	const insert = `INSERT INTO items VALUES ('example');`
	const steps = 65
	read := func(*sql.Conn) error { return nil }
	if err := withSQLiteDataImport(ctx, schema, []string{insert}, steps, read); err != nil {
		t.Fatalf("one normal query was refused: %v", err)
	}
	for _, batch := range [][]string{slices.Repeat([]string{insert}, 20), {strings.Repeat(insert, 20)}} {
		if err := withSQLiteDataImport(ctx, schema, batch, steps, read); !errors.Is(err, errSQLiteImportBudget) {
			t.Fatalf("short operations bypassed the aggregate budget: %v", err)
		}
	}
}

func TestSQLiteDataImportBoundsOperationShape(t *testing.T) {
	ctx := t.Context()
	const schema = `
		CREATE TABLE items (name TEXT);
		CREATE TABLE labels (name TEXT UNIQUE);
		CREATE TABLE kinds (name TEXT UNIQUE);
		INSERT INTO labels VALUES ('source');
		INSERT INTO kinds VALUES ('lookup');
	`
	// Keywords inside inert values, quoted column names and comments
	// remain valid, as do constant multi-row VALUES.
	normal := "INSERT INTO [items] (\"name\") VALUES ('order'), ('owner''s copy'); /* ordinary select comment */"
	lookup := `INSERT INTO items SELECT label.name FROM labels label, kinds kind WHERE kind.name = 'lookup';`
	filter := `UPDATE items SET name = 'selected' WHERE name IN ('order', 'source');`
	if err := WithSQLiteDataImport(ctx, schema, []string{normal, lookup, filter}, func(conn *sql.Conn) error {
		var count int
		if err := conn.QueryRowContext(ctx, "SELECT count(name) FROM items WHERE name = 'selected'").Scan(&count); err != nil {
			return err
		}
		if count != 2 {
			t.Fatalf("updated %d rows, want 2", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, operation string
		expected        error
	}{
		{"same-table source", "INSERT INTO items SELECT name FROM items;", errSQLiteImportShape},
		{"sorted lookup", "INSERT INTO items SELECT name FROM labels ORDER BY name;", errSQLiteImportShape},
		{"return rows", "INSERT INTO items VALUES ('label') RETURNING name;", errSQLiteImportRows},
		{"unclosed transaction", "BEGIN; INSERT INTO items VALUES ('label');", nil},
		{"savepoint", "SAVEPOINT fixture; RELEASE fixture;", nil},
		{"long expression list", "UPDATE items SET name = 'selected' WHERE name IN (" + strings.Repeat("'fixture',", sqliteImportMaxListItems) + "'last');", errSQLiteImportShape},
		{"many value rows", "INSERT INTO items VALUES " + strings.Repeat("('fixture'),", sqliteImportMaxListItems) + "('last');", errSQLiteImportShape},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := WithSQLiteDataImport(ctx, schema, []string{tc.operation}, func(*sql.Conn) error {
				t.Fatal("read ran after rejected operation")
				return nil
			})
			if result == nil || tc.expected != nil && !errors.Is(result, tc.expected) {
				t.Fatalf("operation returned %v, want rejection", result)
			}
		})
	}
}

func TestSQLiteDataImportBoundsStatementLength(t *testing.T) {
	const schema = `CREATE TABLE items (name TEXT);`
	const statement = `INSERT INTO items VALUES ('example');`
	operations := []string{strings.Repeat(statement, sqliteImportMaxStatementSQL/len(statement)+1)}
	if err := WithSQLiteDataImport(t.Context(), schema, operations, func(*sql.Conn) error { return nil }); err != nil {
		t.Fatalf("operation of individually small statements was refused: %v", err)
	}
	operations[0] = "INSERT INTO items /*" + strings.Repeat(" ", sqliteImportMaxStatementSQL) + "*/ VALUES ('example');"
	if err := WithSQLiteDataImport(t.Context(), schema, operations, func(*sql.Conn) error {
		t.Fatal("read ran after oversized statement")
		return nil
	}); err == nil {
		t.Fatal("oversized statement was accepted")
	}
}

func TestSQLiteImportCountsListsAcrossOneStatement(t *testing.T) {
	list := func(size int) string { return strings.Repeat("'fixture',", size-1) + "'last'" }
	const update = "UPDATE items SET name = 'selected' WHERE name IN (%s) OR name IN (%s);"
	half := sqliteImportMaxListItems / 2
	if !sqliteImportDataShape(fmt.Sprintf(update, list(half), list(half))) {
		t.Fatal("two short lists at the statement limit were refused")
	}
	if sqliteImportDataShape(fmt.Sprintf(update, list(half), list(half+1))) {
		t.Fatal("two short lists exceeded the statement limit")
	}
}

func TestSQLiteImportProfilarrQueryShapes(t *testing.T) {
	// Dictionarry-Hub/database v2 at 7f8638abd, ops 47, 108 and 94.
	const insert = `INSERT INTO quality_profile_languages (quality_profile_name, language_name, type)
SELECT '1080p Remux', 'Any', 'simple'
WHERE NOT EXISTS (SELECT 1 FROM quality_profile_languages WHERE quality_profile_name = '1080p Remux');`
	const remove = `DELETE FROM quality_group_members
WHERE quality_profile_name = '1080p Streaming' AND quality_group_name = '1080p Streaming'
  AND (SELECT COUNT(*) FROM quality_group_members WHERE quality_profile_name = '1080p Streaming' AND quality_group_name = '1080p Streaming') = 9
  AND NOT EXISTS (SELECT 1 FROM quality_group_members
    WHERE quality_profile_name = '1080p Streaming' AND quality_group_name = '1080p Streaming'
      AND quality_name NOT IN ('Bluray-1080p', 'WEBDL-1080p', 'Bluray-720p', 'WEBDL-720p', 'WEBDL-480p', 'DVD', 'HDTV-1080p', 'HDTV-720p', 'SDTV'))
  AND (NOT EXISTS (SELECT 1 FROM quality_group_members
    WHERE quality_profile_name = '1080p Streaming' AND quality_group_name = '1080p Streaming'
      AND NOT ((quality_name = 'Bluray-1080p' AND position = 0) OR (quality_name = 'WEBDL-1080p' AND position = 1)
        OR (quality_name = 'Bluray-720p' AND position = 2) OR (quality_name = 'WEBDL-720p' AND position = 3)
        OR (quality_name = 'WEBDL-480p' AND position = 4) OR (quality_name = 'DVD' AND position = 5)
        OR (quality_name = 'HDTV-1080p' AND position = 6) OR (quality_name = 'HDTV-720p' AND position = 7)
        OR (quality_name = 'SDTV' AND position = 8)))
    OR NOT EXISTS (SELECT 1 FROM quality_group_members
      WHERE quality_profile_name = '1080p Streaming' AND quality_group_name = '1080p Streaming' AND position != 0));`
	const update = `UPDATE quality_profile_languages SET language_name = 'English'
WHERE EXISTS (SELECT 1 FROM quality_group_members, quality_profile_languages AS lang
  WHERE quality_name = 'Remux-2160p' AND lang.type = 'simple');`
	var rows []string
	for i, quality := range []string{"Remux-2160p", "Bluray-2160p", "WEBDL-2160p", "Remux-1080p", "Bluray-1080p",
		"WEBDL-1080p", "WEBRip-1080p", "Bluray-720p", "WEBDL-720p", "WEBRip-720p", "Bluray-576p", "Bluray-480p",
		"WEBDL-480p", "DVD", "HDTV-1080p", "HDTV-720p", "SDTV"} {
		rows = append(rows, fmt.Sprintf(`SELECT '2160p Remux' AS quality_profile_name, '2160p Remux' AS quality_group_name, '%s' AS quality_name, %d AS position`, quality, i))
	}
	list := `INSERT INTO quality_group_members (quality_profile_name, quality_group_name, quality_name, position)
WITH can_insert AS (SELECT (SELECT COUNT(*) FROM quality_group_members
  WHERE quality_profile_name = '2160p Remux' AND quality_group_name = '2160p Remux') = 0 AS ok),
new_rows AS (` + strings.Join(rows, "\nUNION ALL\n") + `)
SELECT new_rows.quality_profile_name, new_rows.quality_group_name, new_rows.quality_name, new_rows.position
FROM new_rows CROSS JOIN can_insert WHERE ok;`
	const schema = `
CREATE TABLE quality_profile_languages (quality_profile_name TEXT, language_name TEXT, type TEXT);
CREATE TABLE quality_group_members (quality_profile_name TEXT, quality_group_name TEXT, quality_name TEXT, position INTEGER);`
	var seed strings.Builder
	for i, quality := range []string{"Bluray-1080p", "WEBDL-1080p", "Bluray-720p", "WEBDL-720p", "WEBDL-480p", "DVD", "HDTV-1080p", "HDTV-720p", "SDTV"} {
		fmt.Fprintf(&seed, "INSERT INTO quality_group_members VALUES ('1080p Streaming', '1080p Streaming', '%s', %d);\n", quality, i)
	}
	ctx := t.Context()
	err := WithSQLiteDataImport(ctx, schema, []string{seed.String(), insert, insert, remove, list, list, update}, func(db *sql.Conn) error {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(quality_name) FROM quality_group_members`).Scan(&n); err != nil || n != 17 {
			t.Fatalf("quality members = %d, %v, want 17", n, err)
		}
		var language string
		if err := db.QueryRowContext(ctx, `SELECT MAX(language_name), COUNT(*) FROM quality_profile_languages`).Scan(&language, &n); err != nil || language != "English" || n != 1 {
			t.Fatalf("languages = %d %q, %v, want one English", n, language, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, sql string }{
		{"materializing a nested select", strings.Replace(insert, "NOT EXISTS (SELECT 1", "'Any' IN (SELECT language_name", 1)},
		{"three lookup relations", strings.Replace(update, "FROM quality_group_members", "FROM quality_group_members, quality_group_members AS other", 1)},
		{"unfiltered lookup join", strings.Replace(update, "\n  WHERE quality_name = 'Remux-2160p' AND lang.type = 'simple'", "", 1)},
		{"sorting a lookup", strings.Replace(insert, "= '1080p Remux');", "= '1080p Remux' ORDER BY language_name);", 1)},
		{"grouping the count", strings.Replace(remove, "= '1080p Streaming') = 9", "= '1080p Streaming' GROUP BY quality_name) = 9", 1)},
		{"distinct lookup", strings.Replace(update, "SELECT 1", "SELECT DISTINCT 1", 1)},
		{"window in a count", strings.Replace(remove, "COUNT(*)", "COUNT(*) OVER ()", 1)},
		{"recursive with", strings.Replace(list, "WITH can_insert", "WITH RECURSIVE can_insert", 1)},
		{"deduplicating union", strings.Replace(list, "UNION ALL", "UNION", 1)},
		{"table backed row list", strings.Replace(list, "0 AS position\nUNION", "0 AS position FROM quality_group_members\nUNION", 1)},
		{"unbounded join", strings.Replace(list, "CROSS JOIN can_insert", "CROSS JOIN quality_group_members", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sqliteImportDataShape(tc.sql) {
				t.Fatal("unsafe shape was accepted")
			}
		})
	}
}

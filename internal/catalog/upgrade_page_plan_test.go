package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// An upgrade step hands SQLite a page as a list of values. From some hundreds of them on
// it matched the list by reading the whole table, once for each page, and the pace of the
// chunks came to rest at just such a size.
func TestUpgradePagesNeverReadTheWholeTable(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite's planner")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// A large library, by its statistics.
	for _, q := range []string{
		`INSERT INTO catalog_titles(key,type,title,sort_title) VALUES(4000000000000001,'episode','t','t')`,
		`ANALYZE`,
		`UPDATE sqlite_stat1 SET stat='3900000'||substr(stat,instr(stat||' ',' ')) WHERE tbl LIKE 'catalog_%'`,
		`ANALYZE sqlite_schema`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		name, table, row string
		update           func(ctx context.Context, tx *sql.Tx, values []string) (string, error)
	}
	pages := []page{{"child ratings", "catalog_titles", "(CAST(? AS BIGINT),CAST(? AS TEXT),CAST(? AS TEXT),CAST(? AS INTEGER),1)",
		func(ctx context.Context, _ *sql.Tx, values []string) (string, error) {
			return childRatingPageUpdate(ctx, values), nil
		}}}
	for _, spec := range sqliteUnicodeFoldColumns {
		key := spec.pkCol
		if spec.pkKind == foldPKComposite {
			key += "," + spec.col
		}
		pages = append(pages, page{"fold of " + spec.table + "." + spec.col, "t", "(?,?,?)", func(ctx context.Context, tx *sql.Tx, values []string) (string, error) {
			order, err := store.KeyOrder(ctx, tx, spec.table, strings.Split(key, ",")...)
			update, _ := unicodeFoldPageUpdate(spec, order, values)
			return update, err
		}})
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, p := range pages {
		for rows := 8; rows <= 2000; rows += rows / 2 {
			query, err := p.update(ctx, tx, slices.Repeat([]string{p.row}, rows))
			if err != nil {
				t.Fatal(err)
			}
			args := slices.Repeat([]any{""}, strings.Count(query, "?"))
			read, err := tx.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
			if err != nil {
				t.Fatalf("%s: %v", p.name, err)
			}
			for read.Next() {
				var id, parent, unused int
				var step string
				if err := read.Scan(&id, &parent, &unused, &step); err != nil {
					t.Fatal(err)
				}
				if step == "SCAN "+p.table || strings.HasPrefix(step, "SCAN "+p.table+" ") {
					t.Errorf("%s: a page of %d rows reads the whole table (%s)", p.name, rows, step)
				}
			}
			if err := read.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

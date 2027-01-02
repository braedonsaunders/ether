package app

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// functionsOf041 are the functions that 0.4.1 registers with SQLite.
var functionsOf041 = []string{
	"collection_rank_float", "collection_rank_integer", "ether_facet_float_key", "ether_facet_float_label",
	"livetv_search_channel_body", "livetv_search_compact", "livetv_search_fold", "plugin_collection_lexemes",
	"plugin_search_text", "unicode_lower",
}

// Whoever goes back to the version before opens this database with it. A function that it
// doesn't have, in an index, a trigger or a view, ends every write to that table, and
// its backup.
func TestTheVersionBeforeHasEveryFunctionOfTheSchema(t *testing.T) {
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if store.DialectOf(db) != store.SQLite {
		t.Skip("PostgreSQL keeps its functions in the database")
	}
	read := func(query string) (rows [][2]string) {
		t.Helper()
		found, err := db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatal(err)
		}
		defer found.Close()
		for found.Next() {
			var row [2]string
			if err := found.Scan(&row[0], &row[1]); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
		}
		if err := found.Err(); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	var ours []string
	for _, f := range read(`SELECT DISTINCT name,'' FROM pragma_function_list WHERE builtin=0`) {
		ours = append(ours, strings.ToLower(f[0]))
	}
	if !slices.Contains(ours, "unicode_lower") {
		t.Fatalf("SQLite names %d functions of ours, and not one that is there", len(ours))
	}
	called := regexp.MustCompile(`([A-Za-z_][A-Za-z_0-9]*)\s*\(`)
	// A virtual table names its module, which is SQLite's own.
	schema := read(`SELECT type||' '||name,sql FROM sqlite_master WHERE sql IS NOT NULL AND sql NOT LIKE 'CREATE VIRTUAL TABLE%'`)
	if len(schema) < 500 {
		t.Fatalf("only %d entries in the schema", len(schema))
	}
	for _, entry := range schema {
		for _, call := range called.FindAllStringSubmatch(entry[1], -1) {
			if name := strings.ToLower(call[1]); slices.Contains(ours, name) && !slices.Contains(functionsOf041, name) {
				t.Errorf("%s calls %s, which 0.4.1 doesn't have", entry[0], name)
			}
		}
	}
}

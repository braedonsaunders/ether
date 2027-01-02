package pluginitems

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The search reads an item's popularity in Go on SQLite. It is the value SQL reads.
func TestStoredPopularityIsTheOneSQLReads(t *testing.T) {
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if store.DialectOf(db) == store.Postgres {
		t.Skip("PostgreSQL reads an item's popularity in SQL alone")
	}
	read := func(sql, fields string) float64 {
		var value float64
		if err := db.QueryRowContext(t.Context(), "SELECT "+sql+" FROM (SELECT ? AS fields) i", fields).Scan(&value); err != nil {
			t.Fatalf("%s: %v", fields, err)
		}
		return value
	}
	values := []string{`5`, `0`, `-3`, `2.5`, `1e3`, `1E+2`, `1e999`, `-0`, `true`, `false`, `null`, `""`, `"7"`, `" 7 "`, `"\t7\n"`,
		`"7x"`, `"0x10"`, `"+7"`, `".5"`, `"5."`, `"07"`, `"-7"`, `"true"`, `"null"`, `"[7]"`, `"NaN"`, `"Infinity"`, `"1e999"`,
		`"\u0037"`, `"7,5"`, `[7]`, `{"a":7}`, `[]`, `9223372036854775808`, `0.0000001`}
	documents := []string{`{}`, `{"Popularity":9}`, `{"FANS":9,"fans":2}`, `{"popularity":1,"popularity":2}`, `{"nested":{"popularity":9}}`}
	for _, value := range values {
		documents = append(documents, `{"popularity":`+value+`}`, `{"popularity":`+value+`,"fans":4,"listeners":6}`,
			`{"fans":`+value+`,"listeners":6}`, `{"listeners":`+value+`}`)
	}
	want := "COALESCE(" + positiveRankField(false, []string{"popularity", "fans", "listeners"}, false) + ",0)"
	seen := map[float64]bool{}
	for _, fields := range documents {
		got, sql := read("ether_plugin_popularity("+storedPopularityFields+")", fields), read(want, fields)
		if got != sql {
			t.Errorf("%s: %v, SQL reads %v", fields, got, sql)
		}
		seen[sql] = true
	}
	if len(seen) < 8 {
		t.Fatalf("the documents tell too little: %v", seen)
	}
}

package pluginitems

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// What stands above an item can be asked for every title of a page. A library without
// seasons has no item with a parent, and that led SQLite to read the whole library
// each time.
func TestTitlesAboveAreFoundByReference(t *testing.T) {
	_, db := openTestService(t, Options{})
	insert := func(seq int, ref, parent string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,parent_ref,title,sort_title,fields,added_at,updated_at,seen_at)
			VALUES(?,?,'test.above','clip',7,?,'clip',?,?,?,?,1,1,1)`, ref, seq, ref, parent, ref, ref, `{"name":"`+ref+`"}`); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 300; n++ {
		insert(n, fmt.Sprintf("flat-%d", n), "")
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	d := store.DialectOf(db)
	wanted, arg := store.IntegerKeyRows(d, []int64{5, 403})
	query := titlesAboveSQL(wanted)
	if d == store.SQLite {
		for line := range strings.SplitSeq(explainPlanText(t, db, "EXPLAIN QUERY PLAN "+query, arg), "\n") {
			if strings.HasPrefix(line, "SCAN i") {
				t.Errorf("reads the whole library: %s", line)
			}
		}
	}

	insert(401, "show", "")
	insert(402, "season", "show")
	insert(403, "episode", "season")
	rows, err := db.Query(query, arg)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int64
		var plugin, kind, fields string
		if err := rows.Scan(&seq, &plugin, &kind, &fields); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprint(seq, " ", fields))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{`403 {"name":"season"}`, `403 {"name":"show"}`}; !slices.Equal(got, want) {
		t.Errorf("above the items stand %v, want %v", got, want)
	}
}

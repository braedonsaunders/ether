package pluginitems

import (
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// PostgreSQL keeps the references of items and of their genres in different collations. A
// page of a viewer with a blocked genre looks each item's genres up by its reference; when
// it can't use that index it reads every item of the genre for each title.
func TestBlockedGenreFindsTheGenresOfAnItemByIndex(t *testing.T) {
	_, db := openTestService(t, Options{})
	d := store.DialectOf(db)
	if d != store.Postgres {
		t.Skip("PostgreSQL only")
	}
	match, args := titleGenrePredicate(d, true, nil, []string{"Drama"}, true)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(t.Context(), "SET LOCAL enable_seqscan=off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN SELECT i.item_ref FROM plugin_items i WHERE NOT "+match, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	byItem := false
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
		byItem = byItem || strings.Contains(line, "Index Cond:") && strings.Contains(line, "item_ref")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !byItem {
		t.Fatalf("the genres of an item are not found by its reference:\n%s", plan.String())
	}
}

package adapters_test

import (
	"bytes"
	"encoding/json"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestExportPreservesExisting(t *testing.T) {
	h, _, _ := demoLibrary(t)
	ctx := t.Context()
	original := core.KindItem{ID: "act", Level: "artist", Title: "Act", Year: 2008, Fields: map[string]json.RawMessage{"genre": json.RawMessage(`"Jazz"`)}}
	if _, err := h.items.KindUpsert(ctx, keptID, "music", []core.KindItem{original}); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		rows, err := h.db.Query("SELECT * FROM plugin_items WHERE external_id='act'")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		values := make([]any, len(columns))
		for i := range values {
			values[i] = new(any)
		}
		if err := rows.Scan(values...); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := read()
	if n, err := h.items.InsertImportedItems(ctx, keptID, "music", []core.KindItem{{ID: "act", Level: "artist", Title: "Act"}, {ID: "one", Level: "album", Title: "One", ParentID: "act"}}); err != nil || n != 1 {
		t.Fatal(err, n)
	}
	if !bytes.Equal(before, read()) {
		t.Fatal("existing artist changed")
	}
}

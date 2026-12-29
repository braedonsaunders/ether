package pluginitems

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

// A trigger on PostgreSQL that looks for a value of its row in a column of the default
// collation has to name that collation when its own column is in "C". Otherwise it can't
// use the index and reads the table whole, for each row that changes.
func TestTriggersLookUpReferencesInTheirCollation(t *testing.T) {
	_, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL only")
	}
	functions, places, err := TriggersWithoutCollation(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(functions) != 0 {
		t.Errorf("these triggers read a table whole to look a reference up: %v", functions)
	}
	if places < 30 {
		t.Errorf("only %d places were found: the rule no longer reads the triggers", places)
	}
}

// The collation is added where a table of the default collation is asked, in any wording,
// and only once.
func TestRefCollationIsNamedWhereItIsMissing(t *testing.T) {
	collation := map[string]string{"plugin_items.item_ref": "C", "plugin_facet_number_member.item_ref": "C", "plugin_title_genres.item_ref": "default",
		"plugin_item_parts.item_ref": "default", "plugin_playlist_order.member_ref": "default", "plugin_playlist_order.live": ""}
	for name, tc := range map[string]struct{ have, want string }{
		"as it was": {`BEGIN DELETE FROM plugin_title_genres WHERE item_ref=OLD.item_ref; END;`,
			`BEGIN DELETE FROM plugin_title_genres WHERE item_ref=OLD.item_ref COLLATE "default"; END;`},
		"another wording": {"DELETE FROM plugin_title_genres\n\tg WHERE g.item_ref = OLD.item_ref AND g.genre<>'';",
			"DELETE FROM plugin_title_genres\n\tg WHERE g.item_ref = OLD.item_ref COLLATE \"default\" AND g.genre<>'';"},
		"half of it named": {`UPDATE plugin_playlist_order SET live=0 WHERE member_ref=OLD.item_ref COLLATE "default"; UPDATE plugin_playlist_order SET live=1 WHERE member_ref=NEW.item_ref;`,
			`UPDATE plugin_playlist_order SET live=0 WHERE member_ref=OLD.item_ref COLLATE "default"; UPDATE plugin_playlist_order SET live=1 WHERE member_ref=NEW.item_ref COLLATE "default";`},
		"its own collation": {`DELETE FROM plugin_facet_number_member WHERE item_ref=OLD.item_ref;`, `DELETE FROM plugin_facet_number_member WHERE item_ref=OLD.item_ref;`},
		"both in one": {`SELECT COUNT(*) FROM plugin_item_parts p WHERE p.item_ref=NEW.item_ref AND EXISTS(SELECT 1 FROM plugin_items WHERE item_ref=NEW.item_ref);`,
			`SELECT COUNT(*) FROM plugin_item_parts p WHERE p.item_ref=NEW.item_ref COLLATE "default" AND EXISTS(SELECT 1 FROM plugin_items WHERE item_ref=NEW.item_ref);`},
	} {
		f := pluginTrigger{on: "plugin_items", function: tc.have, collation: collation}
		got, _ := f.nameCollation()
		if got != tc.want {
			t.Errorf("%s: %s", name, got)
		}
		if name == "its own collation" {
			f.function = strings.ReplaceAll(got, ";", defaultCollation+";")
			if places := f.lookups(); len(places) != 1 || !places[0].lost {
				t.Errorf("a collation the column doesn't have isn't seen: %+v", places)
			}
		}
		f.function = got
		if again, places := f.nameCollation(); again != got || places != 0 {
			t.Errorf("%s, once more: %s", name, again)
		}
	}
}

// A server can have a function in the wording of an older version, or one of its own.
func TestRefCollationReachesAnOlderFunction(t *testing.T) {
	ctx := t.Context()
	_, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL only")
	}
	if _, err := db.ExecContext(ctx, `CREATE OR REPLACE FUNCTION plugin_sync_title_genres() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 DELETE FROM plugin_title_genres AS g
 WHERE g.item_ref = OLD.item_ref;
 RETURN NULL;
END $$;`); err != nil {
		t.Fatal(err)
	}
	if left, _, err := TriggersWithoutCollation(ctx, db); err != nil || !slices.Equal(left, []string{"plugin_sync_title_genres"}) {
		t.Fatalf("the older one isn't seen: %v, %v", left, err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := nameRefCollations(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if left, _, err := TriggersWithoutCollation(ctx, tx); err != nil || len(left) != 0 {
		t.Fatalf("left: %v, %v", left, err)
	}
}

// The genres of items a server has already are filled in, also those of a chunk that was
// begun before, and a plan kept for any range finds them by their item.
func TestTitleGenresOfStoredItemsAreFilledIn(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	decl := plugins.MediaKindMeta{
		Key: "clip", Label: "Clips", Library: plugins.KindLibraryDecl{Name: "Clips"},
		Levels: []plugins.KindLevel{{Key: "clip", Label: "Clip", Playable: true}},
		Fields: []plugins.KindField{{Key: "genre", Type: "string", Label: "Genre", Indexed: true}},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, "community.genres", 45, decl, false); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	for i := range 12 {
		items = append(items, core.KindItem{ID: fmt.Sprintf("g%02d", i), Level: "clip", Title: fmt.Sprintf("Clip %02d", i), Playable: true,
			Fields: map[string]json.RawMessage{"genre": rawJSON(t, fmt.Sprintf("Genre %d", i%4))}})
	}
	if _, err := s.UpsertItems(ctx, "community.genres", "clip", items); err != nil {
		t.Fatal(err)
	}
	genres := func() (out []string) {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT item_ref||'|'||genre FROM plugin_title_genres`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(err)
			}
			out = append(out, row)
		}
		slices.Sort(out)
		return out
	}
	want := genres()
	if len(want) != 12 {
		t.Fatalf("the trigger wrote %d genres", len(want))
	}
	for _, left := range []string{"DELETE FROM plugin_title_genres", "UPDATE plugin_title_genres SET genre='old'", "SELECT 1"} {
		if _, err := db.ExecContext(ctx, left); err != nil {
			t.Fatal(err)
		}
		for _, statement := range titleGenreChunk(store.DialectOf(db) == store.Postgres) {
			if _, err := db.ExecContext(ctx, strings.ReplaceAll(statement, "$range", "(plugin_items.item_ref<>'')")); err != nil {
				t.Fatal(statement, err)
			}
		}
		if got := genres(); !slices.Equal(got, want) {
			t.Errorf("after %s: %v, want %v", left, got, want)
		}
	}
}

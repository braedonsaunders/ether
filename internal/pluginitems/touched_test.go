package pluginitems

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A plugin's tidying up takes nothing a viewer has touched, nor what that is in or what is
// in it. A play alone keeps nothing, and what is really gone goes all the same.
func TestDeleteLeavesWhatAViewerTouched(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{})
	setupViewerStateTables(t, db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO state_playlists(id,user_id,title) VALUES(1,7,'Later')`)
	const plugin = "community.books"
	if _, err := s.UpsertKind(ctx, plugin, 10, sampleBookDecl(), false); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	for _, id := range []string{"starred", "rated", "listed", "resumed", "read", "played", "untouched", "part"} {
		items = append(items, core.KindItem{ID: "in-" + id, Level: "series", Title: id}, core.KindItem{ID: id, Level: "book", ParentID: "in-" + id, Title: id})
	}
	items = append(items, core.KindItem{ID: "beside", Level: "book", ParentID: "in-starred", Title: "beside"},
		core.KindItem{ID: "whole", Level: "series", Title: "whole"}, core.KindItem{ID: "in-whole", Level: "book", ParentID: "whole", Title: "in whole"})
	if _, err := s.KindUpsert(ctx, plugin, "book", items); err != nil {
		t.Fatal(err)
	}
	seq := func(id string) (n int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT seq FROM plugin_items WHERE item_ref=?`, string(core.NewItemRef(plugin, "book", id))).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	key := func(id string) int64 { return int64(core.PluginKey(seq(id))) }
	for _, id := range []string{"starred", "whole"} {
		exec(`INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES(7,'title',?,1)`, core.RatingKey(key(id)).String())
	}
	exec(`INSERT INTO state_watch(user_id,rating_key,user_rating) VALUES(7,?,8)`, key("rated"))
	exec(`INSERT INTO state_watch(user_id,rating_key,view_offset_ns) VALUES(7,?,1)`, key("resumed"))
	exec(`INSERT INTO state_watch(user_id,rating_key,reading_locator,reading_fraction) VALUES(7,?,'p4',0.4)`, key("read"))
	exec(`INSERT INTO state_watch(user_id,rating_key,view_count) VALUES(7,?,3)`, key("played"))
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key) VALUES(1,1,?)`, key("listed"))
	exec(`INSERT INTO plugin_item_parts(item_ref,part_index,seq) VALUES(?,0,900001)`, string(core.NewItemRef(plugin, "book", "part")))
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key) VALUES(1,2,?)`, int64(core.PluginKey(900001)))

	left := func() (ids []string) {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT external_id FROM plugin_items`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		return ids
	}
	asked := []string{"in-starred", "in-rated", "in-listed", "in-resumed", "in-read", "in-played", "in-untouched", "in-part", "whole", "missing"}
	kept, err := s.KindDeleteUntouched(ctx, plugin, "book", asked)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"in-starred", "in-rated", "in-listed", "in-resumed", "in-read", "in-part", "whole"}; !slices.Equal(kept, want) {
		t.Errorf("kept %q, want %q", kept, want)
	}
	if got, want := left(), []string{"in-listed", "in-part", "in-rated", "in-read", "in-resumed", "in-starred", "in-whole", "listed", "part", "rated", "read", "resumed", "starred", "whole"}; !slices.Equal(got, want) {
		t.Errorf("left %q, want %q", got, want)
	}
	if kept, err := s.KindDeleteUntouched(ctx, plugin, "book", []string{"whole", "in-whole"}); err != nil || len(kept) != 2 {
		t.Errorf("nothing to delete: kept %q, %v", kept, err)
	}
	if err := s.KindDelete(ctx, plugin, "book", asked); err != nil || len(left()) != 0 {
		t.Errorf("what is gone: %q, %v", left(), err)
	}
}

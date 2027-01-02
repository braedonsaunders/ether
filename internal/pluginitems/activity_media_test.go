package pluginitems

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stats"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryActivityMedia(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	s := stats.New(db, stats.Options{PluginMedia: ActivityMedia, Now: func() time.Time { return now }})
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO plugins_installed(id,name,version,manifest,installed_at,updated_at)
		VALUES('reader','Example Reader','1','{}',0,0)`)
	exec(`INSERT INTO plugin_kinds(plugin_id,kind_key,library_id,decl,decl_hash)
		VALUES('reader','books',1,'{"key":"books","media":"book","levels":[{"key":"leaf","playable":true}]}','book')`)
	exec(`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,added_at,updated_at,seen_at)
		VALUES(?,42,'reader','books',1,'book','leaf','A book','A book',0,0,0)`, string(core.NewItemRef("reader", "books", "book")))
	exec(`INSERT INTO plugin_item_parts(item_ref,part_index,seq) VALUES(?,0,44)`, string(core.NewItemRef("reader", "books", "book")))
	chapter, _ := core.PluginChapterKey(core.PluginKey(42), 3)
	part, _ := core.PluginPartKey(core.PluginKey(42), 1)

	for _, row := range []struct {
		id       string
		key      core.RatingKey
		protocol string
	}{{"film", core.MovieKey(1), "plex"}, {"book", core.PluginKey(42), "plugin:reader"}, {"unknown", core.PluginKey(43), "plugin:reader"},
		{"chapter", chapter, "plugin:reader"}, {"part", part, "plugin:reader"}, {"stored-part", core.PluginKey(44), "plugin:reader"}} {
		exec(`INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,client_protocol,decision,started,updated,bytes)
			VALUES(?,1,?,'Viewer',?,'','',?,'directplay',?,?,1)`, row.id, row.key, row.id, row.protocol, now.Add(-time.Minute).Unix(), now.Unix())
	}
	rows, err := s.History(ctx, now.Add(-time.Hour), now, 0, 10)
	if err != nil || len(rows) != 6 {
		t.Fatalf("history = %+v, %v", rows, err)
	}
	for _, row := range rows {
		if plugin := row.ID != "film"; row.PluginItem != plugin || (row.PluginName == "Example Reader") != plugin {
			t.Errorf("history plugin metadata for %s: %+v", row.ID, row)
		}
		want := core.MediaClassBook
		if row.ID == "film" || row.ID == "unknown" {
			want = ""
		}
		if row.MediaClass != want {
			t.Errorf("history class for %s = %q", row.ID, row.MediaClass)
		}
	}
	detail, err := s.PlayByID(ctx, "book")
	if err != nil || detail["mediaClass"] != "book" || detail["pluginName"] != "Example Reader" {
		t.Fatalf("book detail = %+v, %v", detail, err)
	}
}

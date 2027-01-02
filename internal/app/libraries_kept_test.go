package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestKeptConsoleStorage(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	const id = "community.example.demomusic"
	lib, err := a.libraries.UpsertPluginLibrary(ctx, id, "music", libraries.PluginLibraryDecl{Name: "Demo Music"})
	if err != nil {
		t.Fatal(err)
	}
	c := &librariesConsole{app: a}
	items, _, err := c.services()
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := plugins.New(plugins.Deps{DB: a.db})
	if err != nil {
		t.Fatal(err)
	}
	items.SetCaller(mgr)
	decl := plugins.MediaKindMeta{Key: "music", Label: "Music", Library: plugins.KindLibraryDecl{Name: "Demo Music", KeptOnly: &plugins.KeptSetting{Setting: "size", Value: "own"}}, Levels: []plugins.KindLevel{
		{Key: "artist", Label: "Artist", Container: true},
		{Key: "album", Label: "Album", Parent: "artist", Container: true},
		{Key: "track", Label: "Track", Parent: "album", Playable: true},
	}, Sync: plugins.KindSyncDecl{Mode: plugins.KindSyncPull}}
	if _, err := items.UpsertKind(ctx, id, lib.ID, decl, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO plugins_settings(plugin,settings) VALUES(?, '{"size":"own"}')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := items.KindUpsert(ctx, id, "music", []core.KindItem{
		{ID: "a", Level: "artist", Title: "Artist"}, {ID: "b", Level: "album", ParentID: "a", Title: "Day"}, {ID: "c", Level: "track", ParentID: "b", Title: "Song", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec("INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) SELECT 1,'title',CAST(seq+? AS TEXT),1 FROM plugin_items WHERE external_id='b' AND plugin_id=?", core.PluginKeyOffset, id); err != nil {
		t.Fatal(err)
	}
	levels, counts, err := items.ConsoleTallies(ctx, []core.Library{lib})
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []*consolePluginTallies{nil, {levels: levels, plugins: counts}} {
		dto := c.decorateLocalized(ctx, lib, "en", page)
		if dto.NoVisibleTitles || dto.StoredItems == nil || *dto.StoredItems != 3 || dto.PluginItems == nil || *dto.PluginItems != 3 || dto.ContainerCount == nil || *dto.ContainerCount != 1 || dto.ItemCount == nil || *dto.ItemCount != 0 {
			t.Errorf("console %+v", dto)
		}
	}
}

package adapters_test

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/favorites"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	_ "github.com/braedonsaunders/ether/internal/watchlist"
)

const keptID = "community.example.demo"

func demoLibrary(t *testing.T) (*kindTestHarness, core.Library, func(string)) {
	h := newKindTestHarness(t, time.Second, nil)
	h.rt.routes["/ether/configure"] = func(plugins.Request) (plugins.Response, error) { return plugins.Response{Status: 200}, nil }
	installStudioManifest(t, h.mgr, map[string]any{"id": keptID, "version": "1.0.0", "name": "Demo", "ether": map[string]any{
		"protocol": 1, "kind": "content", "summary": "Demo music", "runtime": map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
		"capabilities": []string{"catalog_provider", "kind_resolver"},
		"settings":     map[string]any{"type": "object", "properties": map[string]any{"size": map[string]any{"type": "string", "default": "standard"}}},
		"contributes": map[string]any{"mediaKinds": []any{map[string]any{"key": "music", "label": "Music", "media": "music",
			"fields":  []map[string]any{{"key": "genre", "type": "string", "label": "Genre", "indexed": true}, {"key": "era", "type": "enum", "label": "Era", "indexed": true, "enum": []string{"1990s", "2000s", "2020s"}}, {"key": "guests", "type": "people", "label": "Guests", "indexed": true}},
			"browse":  map[string]any{"sorts": []string{"added", "title"}, "facets": []string{"genre", "guests", "year", "era"}},
			"present": map[string]any{"vela": map[string]any{"type": "shows"}, "mediaBrowser": map[string]any{"collectionType": "music"}},
			"library": map[string]any{"name": "Music", "shelves": []map[string]any{{"key": "demo", "label": "Demo albums", "level": "album", "sort": "added", "direction": "desc"}}, "keptOnly": map[string]string{"setting": "size", "value": "own"}},
			"levels":  []any{map[string]any{"key": "artist", "label": "Artist", "container": true}, map[string]any{"key": "album", "parent": "artist", "label": "Album", "container": true}, map[string]any{"key": "track", "parent": "album", "label": "Track", "playable": true}},
			"sync":    map[string]any{"mode": "pull", "intervalSeconds": 3600},
		}}}}}, nil)
	return h, pluginLibraryOf(t, h, keptID), func(size string) {
		t.Helper()
		if _, err := h.mgr.Configure(t.Context(), keptID, map[string]any{"size": size}); err != nil {
			t.Fatal(err)
		}
	}
}
func TestKeptLibrary(t *testing.T) {
	h, lib, set := demoLibrary(t)
	ctx := t.Context()
	_, err := h.items.KindUpsert(ctx, keptID, "music", []core.KindItem{{ID: "a", Level: "artist", Title: "Demo Artist"}, {ID: "b", Level: "album", Title: "Demo Album", ParentID: "a"}, {ID: "c", Level: "track", Title: "Demo Song", ParentID: "b", Playable: true}})
	if err != nil {
		t.Fatal(err)
	}
	var album core.RatingKey
	if err = h.db.QueryRow("SELECT seq+? FROM plugin_items WHERE external_id='b'", core.PluginKeyOffset).Scan(&album); err != nil {
		t.Fatal(err)
	}
	count := func(want int) {
		t.Helper()
		for _, id := range []int64{1, 2} {
			n, err := h.catalog.Count(core.WithCatalogViewer(ctx, &core.User{ID: id}), lib)
			if err != nil || n != want {
				t.Fatalf("viewer %d got %d want %d: %v", id, n, want, err)
			}
		}
	}
	count(1)
	set("own")
	if _, err = h.items.SyncKind(ctx, keptID, "music", pluginitems.SyncOptions{FullWalk: true, Force: true}); err != nil {
		t.Fatal(err)
	}
	count(0)
	for range 2 {
		p, err := h.items.DiscoveryPolicy(ctx, lib)
		if err != nil {
			t.Fatal(err)
		}
		got, err := h.items.Search(ctx, pluginitems.SearchQuery{LibraryID: lib.ID, Policy: p.ForSearch(), Query: "Demo Artist", Limit: 5})
		if err != nil || len(got.Items) != 1 {
			t.Fatalf("search %d: %v", len(got.Items), err)
		}
	}
	set("standard")
	count(1)
	set("own")
	count(0)
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) VALUES(1,'title',?,1)", fmt.Sprint(int64(album))); err != nil {
		t.Fatal(err)
	}
	synced := make(chan error, 1)
	go func() {
		_, err := h.items.SyncKind(ctx, keptID, "music", pluginitems.SyncOptions{FullWalk: true})
		synced <- err
	}()
	// The SQLite test database has one connection. Release it before waiting.
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-synced; err != nil {
		t.Fatal(err)
	}
	count(1)
	kids, err := h.catalog.Children(ctx, album, false, "", 10)
	if err != nil || len(kids.Items) != 1 {
		t.Fatalf("children %d %v", len(kids.Items), err)
	}
	page, ok, err := h.catalog.MusicParentItems(ctx, lib, []frontend.MusicParentGroup{{Keys: []core.RatingKey{album}}}, frontend.ItemQuery{Level: "track", Limit: 10})
	if !ok || err != nil || len(page.Items) != 1 {
		t.Fatalf("AlbumIds %d %v %v", len(page.Items), ok, err)
	}
}
func TestKeptProjection(t *testing.T) {
	if os.Getenv("ETHER_KEPT_SCALE") != "1" {
		t.Skip("set ETHER_KEPT_SCALE=1 to populate 250,000 demo rows")
	}
	h, lib, set := demoLibrary(t)
	ctx := t.Context()
	exec := func(s string, args ...any) {
		t.Helper()
		if _, err := h.db.ExecContext(ctx, s, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,parent_ref,level,title,sort_title,added_at,updated_at,seen_at)
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<250000)
 SELECT 'pk:community.example.demo:music:'||i,i,'community.example.demo','music',?,''||i,
 CASE WHEN i<=150 OR i>10150 THEN '' WHEN i>5650 OR i<=650 THEN 'pk:community.example.demo:music:'||(1+i%150) ELSE 'pk:community.example.demo:music:'||(151+(i-651)/10) END,
 CASE WHEN i<=150 OR i>10150 THEN 'artist' WHEN i>5650 OR i<=650 THEN 'album' ELSE 'track' END,'Demo '||i,'demo '||i,1,1,1 FROM n`, lib.ID)
	exec("INSERT INTO state_watch(user_id,rating_key,view_count) SELECT 1+seq%2,seq+?,1 FROM plugin_items WHERE level='track'", core.PluginKeyOffset)
	for start := 0; start < 1000000; start += 5000 {
		exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<5000)
 INSERT INTO state_watch(user_id,rating_key,view_count) SELECT 1+i%1000,i+?,1 FROM n`, start)
	}
	exec("INSERT INTO state_playlists(id,user_id,title) VALUES(1,1,'Demo')")
	exec(`INSERT INTO state_playlist_items(playlist_id,position,rating_key) SELECT 1,rating_key,rating_key FROM state_watch WHERE rating_key<=50000`)
	exec("ANALYZE state_watch")
	exec("ANALYZE state_playlist_items")
	exec("ANALYZE plugin_items")
	for _, mode := range []string{"standard", "own"} {
		set(mode)
		for _, noTotal := range []bool{true, false} {
			for range 3 {
				start := time.Now()
				page, err := h.catalog.Browse(ctx, lib, frontend.ItemQuery{Level: "artist", NoTotal: noTotal}, "", 50)
				t.Logf("%s noTotal=%t projected=%d total=%d elapsed=%v", mode, noTotal, len(page.Items), page.Total, time.Since(start))
				if err != nil || len(page.Items) != 50 || mode == "own" && !noTotal && page.Total != 150 {
					t.Fatalf("browse: %v", err)
				}
			}
		}
	}
	exec("DELETE FROM state_watch WHERE rating_key>?", core.PluginKeyOffset)
	exec("INSERT INTO state_watch(user_id,rating_key,view_count) SELECT 1+seq%2,seq+?,1 FROM plugin_items WHERE level='album'", core.PluginKeyOffset)
	exec("INSERT INTO plugin_item_fields(item_ref,field,v_text) SELECT item_ref,'genre','Style '||(seq%20) FROM plugin_items WHERE level='album'")
	for range 3 {
		start := time.Now()
		page, err := h.catalog.Browse(ctx, lib, frontend.ItemQuery{Level: "album", Recursive: true}, "", 50)
		t.Logf("5000 albums projected=%d total=%d elapsed=%v", len(page.Items), page.Total, time.Since(start))
		if err != nil || len(page.Items) != 50 || page.Total != 5000 {
			t.Fatal(err)
		}
		start = time.Now()
		genres, err := h.catalog.FacetsAtLevel(ctx, lib, "album", "genre")
		t.Logf("5000 albums grouped=%d elapsed=%v", len(genres), time.Since(start))
		started := time.Now()
		var total int
		for _, level := range []string{"album", "track"} {
			q := pluginitems.BrowseQuery{LibraryID: lib.ID, Level: level, Limit: 500, NoTotal: true}
			for {
				pg, e := h.items.Browse(ctx, q)
				if e != nil {
					t.Fatal(e)
				}
				total += len(pg.Items)
				if pg.NextCursor == "" {
					break
				}
				q.Cursor = pg.NextCursor
			}
		}
		t.Logf("Subsonic browse loop rows=%d elapsed=%v", total, time.Since(started))
		if err != nil || len(genres) != 20 || genres[0].Count != 250 {
			t.Fatalf("%v %v", genres, err)
		}
	}

}

func TestKeptGenres(t *testing.T) {
	h, lib, set := demoLibrary(t)
	ctx := t.Context()
	for _, genre := range []string{"Night", "Day"} {
		b, _ := json.Marshal(genre)
		if _, err := h.items.KindUpsert(ctx, keptID, "music", []core.KindItem{{ID: genre, Level: "artist", Title: genre, Fields: map[string]json.RawMessage{"genre": b}}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(n int) {
		t.Helper()
		genres, err := h.catalog.Facets(ctx, lib, "genre")
		if err != nil || len(genres) != n || n == 1 && (genres[0].Title != "Night" || genres[0].Count != 1) {
			t.Fatalf("genres %v want %d: %v", genres, n, err)
		}
	}
	set("own")
	check(0)
	if _, err := h.db.Exec("INSERT INTO state_watch(user_id,rating_key,user_rating) SELECT 2,seq+?,8 FROM plugin_items WHERE external_id='Night'", core.PluginKeyOffset); err != nil {
		t.Fatal(err)
	}
	check(1)
	set("standard")
	check(2)
}

func TestKeptListingMatrix(t *testing.T) {
	h, lib, set := demoLibrary(t)
	ctx := t.Context()
	h.users[2] = &core.User{ID: 2, Username: "guest", AllowedLibraries: []core.LibraryID{lib.ID}}
	for _, name := range []string{"Day", "Night"} {
		b, _ := json.Marshal(name)
		era := json.RawMessage(`"2000s"`)
		year := 0
		if name == "Day" {
			year = 2020
			era = json.RawMessage(`"2020s"`)
		}
		guest, _ := json.Marshal([]string{"Guest " + name})
		if _, err := h.items.KindUpsert(ctx, keptID, "music", []core.KindItem{
			{ID: "act" + name, Level: "artist", Title: name, Fields: map[string]json.RawMessage{"genre": b}},
			{ID: name, ParentID: "act" + name, Level: "album", Title: name, Year: year, Fields: map[string]json.RawMessage{"genre": b, "era": era}},
			{ID: "song" + name, ParentID: name, Level: "track", Playable: true, Title: name, Recording: "isrc:ZZAAA0000001", Fields: map[string]json.RawMessage{"guests": guest}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var artists []core.RatingKey
	for _, name := range []string{"actNight", "actDay"} {
		var k core.RatingKey
		if err := h.db.QueryRow("SELECT seq+? FROM plugin_items WHERE external_id=?", core.PluginKeyOffset, name).Scan(&k); err != nil {
			t.Fatal(err)
		}
		artists = append(artists, k)
	}
	view := fmt.Sprint(int64(lib.ID))
	exp := h.experienceFor(t, "vela")
	mb := h.experienceFor(t, "jellyfin")
	for _, step := range []struct {
		mode string
		save int
		want int
	}{{"standard", 0, 2}, {"own", 0, 0}, {"own", 1, 1}, {"standard", 0, 2}, {"own", 0, 1}, {"own", 2, 2}, {"own", -1, 0}} {
		set(step.mode)
		if step.save == 1 {
			if _, err := h.db.Exec("INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) SELECT 1,'title',CAST(seq+? AS TEXT),1 FROM plugin_items WHERE external_id='songDay'", core.PluginKeyOffset); err != nil {
				t.Fatal(err)
			}
		} else if step.save == 2 {
			if _, err := h.db.Exec("INSERT INTO favorites_items(viewer_id,kind,subject_id,added_at) SELECT 1,'title',CAST(seq+? AS TEXT),1 FROM plugin_items WHERE external_id='songNight'", core.PluginKeyOffset); err != nil {
				t.Fatal(err)
			}
		} else if step.save < 0 {
			if _, err := h.db.Exec("DELETE FROM favorites_items WHERE viewer_id=1"); err != nil {
				t.Fatal(err)
			}
		}
		t.Run(fmt.Sprintf("%s-%d", step.mode, step.want), func(t *testing.T) {
			check := func(test string, n int, err error) {
				t.Helper()
				if err != nil || n != step.want {
					t.Errorf("%s got %d want %d: %v", test, n, step.want, err)
				}
			}
			q := pluginitems.BrowseQuery{LibraryID: lib.ID, Level: "album", Limit: 10}
			page, err := h.items.Browse(ctx, q)
			check("albums", len(page.Items), err)
			check("total", page.Total, err)
			if step.want == 1 && len(page.Items) > 0 && page.Items[0].ID != "Day" {
				t.Error("wrong album")
			}
			n, err := h.catalog.Count(ctx, lib)
			check("root count", n, err)
			tally, err := h.items.LibraryTally(ctx, lib.ID)
			check("album tally", tally["album"], err)
			groups, total, err := h.items.Duplicates(ctx, lib.ID, 0, 10)
			if err != nil || len(groups) != step.want/2 || total != len(groups) || len(groups) == 1 && (groups[0].Count != 2 || len(groups[0].Items) != 2) {
				t.Errorf("duplicate groups %d total %d want %d err %v", len(groups), total, step.want/2, err)
			}
			levels, _, err := h.items.ConsoleTallies(ctx, []core.Library{lib})
			if err != nil || levels[lib.ID]["album"] != 2 {
				t.Fatal("storage", levels, err)
			}
			listed, err := h.items.ListedTally(ctx, lib.ID, levels[lib.ID])
			check("console", listed["album"], err)
			raw, err := h.items.StoredTally(ctx, lib.ID)
			if err != nil || raw["track"] != 2 {
				t.Fatal(raw, err)
			}
			visible, pending, err := h.items.ConsoleHasVisible(ctx, lib, "artist")
			if err != nil || pending && step.mode == "own" || !pending && visible != (step.want > 0) {
				t.Error("console visible", visible, err)
			}
			q.ParentRef = " "
			page, err = h.items.Browse(ctx, q)
			check("blank parent", len(page.Items), err)
			q.ParentRef = ""
			_, skipped, _, err := h.items.SkipBrowse(ctx, q, 10)
			check("skip", skipped, err)
			rank, err := h.items.TitleBrowseRank(ctx, q, core.SortTitle, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			err = h.db.QueryRow("SELECT COUNT(*) FROM ("+rank.MembershipSQL+") r", rank.MembershipArgs...).Scan(&n)
			check("rank", n, err)
			rated, err := h.items.HasRatedItems(ctx, q)
			if err != nil || rated != (step.want > 0) {
				t.Error("presence", rated, err)
			}
			preview, err := h.items.PreviewVisibility(ctx, lib, nil, "show")
			if err != nil {
				t.Fatal(err)
			}
			check("preview", preview.(map[string]any)["visible"].(int), err)
			batch := q
			batch.NoTotal = true
			pages, err := h.items.BrowseBatch(ctx, []pluginitems.BrowseQuery{batch, batch})
			if err != nil || len(pages) != 2 {
				t.Fatal(err)
			}
			check("batch", len(pages[1].Items), err)
			pages, err = h.items.BrowseShelfPages(ctx, "demo", true, false, []pluginitems.BrowseQuery{batch})
			if err != nil || len(pages) != 1 {
				t.Fatal(err)
			}
			check("shelf", len(pages[0].Items), err)
			batch.Level = "artist"
			acts, err := h.items.BrowseMusicArtists(ctx, batch, " ", core.SortTitle, false, "album", 0)
			check("music artists", len(acts.Items), err)
			rec, err := h.items.GetKindByLibrary(ctx, lib.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range rec.Decl.Fields {
				for _, offered := range rec.Decl.Browse.Facets {
					if offered == field.Key {
						switch field.Type {
						case "int", "float", "duration", "date":
							t.Fatalf("add a numeric listing row for %s", field.Key)
						}
					}
				}
			}
			buckets, err := h.items.ShelfFacetBuckets(ctx, lib, rec, "genre", 10)
			check("shelf genres", len(buckets), err)
			buckets, err = h.items.FacetBuckets(ctx, lib.ID, "album", nil, "genre")
			check("genre buckets", len(buckets), err)
			fields, err := h.items.FieldValues(ctx, pluginitems.FieldValuesQuery{LibraryID: lib.ID, Level: "album", FieldKey: "genre"})
			check("field values", len(fields.Values), err)
			for _, level := range []string{"", "album"} {
				picker, err := h.items.FieldValues(ctx, pluginitems.FieldValuesQuery{LibraryID: lib.ID, Level: level, FieldKey: "era", IncludeDeclared: true})
				active := 0
				for _, v := range picker.Values {
					if v.Count == 0 && step.mode == "standard" {
						continue
					}
					if v.Count != 1 || v.Value == "1990s" || step.want == 1 && v.Value != "2020s" {
						t.Errorf("unexpected era %q %+v", level, v)
					}
					active++
				}
				check("Era picker at level "+level, active, err)
				all, err := h.items.Facets(ctx, lib.ID, level, "era", 10)
				check("Era values at level "+level, len(all.Values), err)
			}
			year, err := h.items.Facets(ctx, lib.ID, "album", "year", 20)
			if err != nil || len(year.Values) != min(step.want, 1) || len(year.Values) > 0 && year.Values[0].Value != "2020" {
				t.Error("year", year, err)
			}
			dates, err := h.items.FacetCollections(ctx, pluginitems.FacetCollectionsQuery{LibraryID: lib.ID, Level: "album", FieldKey: "year"})
			if err != nil || len(dates.Items) != min(step.want, 1) || len(dates.Items) > 0 && dates.Items[0].Label != "2020" {
				t.Error("years", dates, err)
			}
			guests, err := h.items.FacetPeople(ctx, pluginitems.FacetPeopleQuery{LibraryID: lib.ID, Level: "track", FieldKey: "guests", Query: " "})
			check("people list", len(guests.Items), err)
			if step.want == 1 && len(guests.Items) > 0 && (guests.Items[0].Name != "Guest Day" || guests.Items[0].Count != 1) {
				t.Errorf("guest %+v", guests.Items)
			}
			peopleSearch, err := h.items.FacetPeople(ctx, pluginitems.FacetPeopleQuery{LibraryID: lib.ID, Level: "track", FieldKey: "guests", Query: "Night"})
			if err != nil || len(peopleSearch.Items) != 1 {
				t.Error("explicit guest search", peopleSearch, err)
			}
			check("people count", guests.Total, err)
			people, err := h.items.SearchPeople(ctx, lib.ID, nil, "  ", 10, 10)
			check("people", len(people), err)
			_, found, err := h.items.FindPersonID(ctx, lib.ID, nil, func(_ int64, name string) bool { return name == "Guest Night" })
			if err != nil || found != (step.want == 2) {
				t.Error("find person", found, err)
			}
			people, err = h.items.SearchPeople(ctx, lib.ID, nil, "Night", 10, 10)
			if err != nil || len(people) != 1 {
				t.Error("people search", people, err)
			}
			_, found, err = h.items.FindFacetValue(ctx, lib.ID, "album", "genre", func(v string) bool { return v == "Night" })
			if err != nil || found != (step.want == 2) {
				t.Error("find genre", found, err)
			}
			for _, label := range []string{"Night", "Day"} {
				found, err := h.items.HasFacetValue(ctx, lib.ID, "album", "genre", label)
				if err != nil || found != (step.want == 2 || step.want == 1 && label == "Day") {
					t.Errorf("named genre %s %v %v", label, found, err)
				}
			}
			blank, _, err := h.catalog.MusicParentItems(ctx, lib, nil, frontend.ItemQuery{Level: "album", Limit: 10, Filter: core.Filter{Query: "  "}})
			check("blank query", len(blank.Items), err)
			filtered, _, err := h.catalog.MusicParentItems(ctx, lib, []frontend.MusicParentGroup{{Keys: artists, PersonIDs: []int64{7}}}, frontend.ItemQuery{Level: "album", Limit: 10})
			check("artist filter", len(filtered.Items), err)
			check("artist total", filtered.Total, err)
			search, _, err := h.catalog.MusicParentItems(ctx, lib, nil, frontend.ItemQuery{Level: "album", Limit: 10, Filter: core.Filter{Query: "Night"}})
			if err != nil || len(search.Items) != 1 {
				t.Errorf("real search %d %v", len(search.Items), err)
			}
			cols, err := h.items.FacetCollections(ctx, pluginitems.FacetCollectionsQuery{LibraryID: lib.ID, Level: "album", FieldKey: "genre"})
			check("collections", len(cols.Items), err)
			genres, n, err := mb.FacetPageAtLevel(ctx, h.users[2], core.Device{}, view, "album", "genre", 0, 20)
			check("MediaBrowser genres", len(genres), err)
			check("MediaBrowser genre count", n, err)
			for _, g := range genres {
				q.Facets = map[string][]string{"genre": {g.Title}}
				page, err := h.items.Browse(ctx, q)
				if err != nil || len(page.Items) != 1 || g.Count != 1 || g.Title != page.Items[0].Title {
					t.Errorf("genre %+v: %v", g, err)
				}
			}
			for _, u := range h.users {
				home, err := exp.PluginLibraryRows(ctx, u, core.Device{}, view, "recommended")
				count := 0
				for _, row := range home.Rows {
					if len(row.Items) == 0 {
						t.Errorf("empty Home row %s", row.ID)
					}
					if row.ID == "plugin:"+view+":shelf:demo" {
						count = len(row.Items)
					}
				}
				check("Home "+u.Username, count, err)
			}
		})
	}
}

func TestKeptGuestIdentity(t *testing.T) {
	h, lib, set := demoLibrary(t)
	ctx := t.Context()
	for i, label := range []string{"Guest", "GUEST"} {
		guest, _ := json.Marshal([]string{label})
		if _, err := h.items.KindUpsert(ctx, keptID, "music", []core.KindItem{
			{ID: fmt.Sprint("a", i), Level: "artist", Title: "Act"},
			{ID: fmt.Sprint("b", i), Level: "album", ParentID: fmt.Sprint("a", i), Title: "Album"},
			{ID: fmt.Sprint("c", i), Level: "track", ParentID: fmt.Sprint("b", i), Title: "Song", Playable: true, Fields: map[string]json.RawMessage{"guests": guest}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.db.Exec("INSERT INTO state_watch(user_id,rating_key,view_count) SELECT 1,seq+?,1 FROM plugin_items WHERE level='track'", core.PluginKeyOffset); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"standard", "own"} {
		set(mode)
		page, err := h.items.FacetPeople(ctx, pluginitems.FacetPeopleQuery{LibraryID: lib.ID, Level: "track", FieldKey: "guests"})
		if err != nil || len(page.Items) != 1 || page.Items[0].Count != 2 || page.Items[0].PersonID != core.PluginPersonID("Guest") {
			t.Errorf("%s guests %+v %v", mode, page, err)
		}
		people, err := h.catalog.FacetsAtLevel(ctx, lib, "track", "person")
		if err != nil || len(people) != 1 || people[0].Count != 2 {
			t.Errorf("%s person projection %+v %v", mode, people, err)
		}
	}
}

// Every new Service method requires a decision. Keep exceptions named so
// even a new method returning an existing page or a plain int fails here.
func TestKeptSurface(t *testing.T) {
	groups := map[string]string{
		"TestKeptListingMatrix": `Browse BrowseBatch BrowseMusicArtists BrowseMusicParents BrowseShelfPages ConsoleHasVisible ConsoleTallies Duplicates FacetBuckets FacetCollections FacetPeople Facets FieldValues FindFacetValue FindPersonID HasFacetValue HasRatedItems LibraryTally ListedTally PreviewVisibility SearchPeople ShelfFacetBuckets SkipBrowse StoredTally TitleBrowseRank`,
		"TestKeptLibrary exercises explicit search and opened children": `Search Children`,
		"explicit item, person or recording lookup":                     `ActivityItem GetByExternal GetByKey GetByKeys GetByKeysWithoutArt GetByRef GetByRefs GetByRefsWithoutArt LookupPersonFacetByName LookupPersonFacetsByID PersonByID RecordingItems ShelfArtwork`,
		"opened containers and their members":                           `ArtistReleases ChildrenCountAndFreshness ChildrenFreshness CountMembersMany CountPartsMany DescendantPage GrantedPlaylistOrderedPage GrantedPlaylistPage MemberKeysAfter MembersPage ParentCountsMany ReadDisplayMembers ReadSpokenChildren ReadSpokenHomeFacts ShelfItemCounts SkipDisplayMembers StoredChildrenAfter`,
		"explicit search ranks and projections":                         `LiveSearchItemsStored OrderStoredSearchRanks StoredCollectionSearchRanks StoredContainerSearchRanks StoredPeopleSearchRanks StoredSearchCollectionItems StoredSearchRanks`,
		"storage inspection, matching and sync inventory":               `ConsoleSyncStates CountKindItems GetFacetExpansion GetKind GetKindByLibrary IsSyncRunning KindBackends KindItems KindItemsByID ListKinds ListMatches MaxItemsFor MetadataSources PluginItemCount SyncStateOf`,
		"playback, history and source selection":                        `BestMatch CollectionPart GetPartByKey GetPartCandidates GetPartCandidatesForMetadata GetPartResolution GetPartResolutionForOpen GetPartsByKeys GetResolution ListParts LoadItemHistory LoadTitleHistory MatchItem WatchActivity`,
		"permissions and metadata for specified keys":                   `ApplyDiscoveryScope BlockedByAncestor CollectionCardLibraryPolicy CollectionCardRank CollectionKindLibraries CompilePolicy DiscoveryPolicy FilterDiscoveredRefs FilterVisibleIDs FilterVisibleRefs HasShelfAdmissionWhere HasUnlisted HideGenres ItemHidden LibraryPolicy PluginBrowseReleaseBoundary PreviewPolicy ProjectedBrowseVisibility ProjectedListingVisibility TitleProjectionReady UnlistedStatus`,
		"service lifecycle, settings, revisions":                        `Close CollectionRevision CommittedCatalogueRevision Generation Now SetCaller SetGenresUnknown SetHealth SetJobTracker SetMetadataObserver SetOnSyncEvent SyncGeneration WithConsoleKinds WithLibraryKinds WriteGen`,
		"writes and background work":                                    `AppendPartCandidates BumpGeneration CancelKindSync ClearManualMatch DeleteItems EnsurePartsFromHints FinishFacetExpansion InsertImportedItems InvalidateExactResolution InvalidatePartResolution InvalidateResolution KeepExistingItems KindDelete KindDeleteUntouched KindUpsert KindUpsertWithStats KindUpsertWithUndo MarkFacetExpansionRunning PinItem PinItemAsync PinMatch PruneShelfPublications PruneViewerShelfLibraries PublishCandidateParts PublishShelfAdmission PurgeKind PurgePlugin QueueLibraryOpen ReindexIdle RemoveShelfAdmissionViewer ReplaceCollectionItemsTx ReplaceCollectionPicksTx SaveMatches SaveNegativePartResolution SaveNegativeResolution SavePartCandidates SavePartResolution SaveParts SaveResolution SaveTrackPartMiss SeedPartCandidates StageCollectionPicksTx StartKindSync StartManualSync StopKindSync StopPluginSync SyncKind UpsertItems UpsertItemsWithAdded UpsertItemsWithStats UpsertKind UpsertPinnedItems UpsertPinnedItemsWithAdded`,
	}
	covered := map[string]string{}
	for why, names := range groups {
		for _, name := range strings.Fields(names) {
			covered[name] = why
		}
	}
	service := reflect.TypeOf((*pluginitems.Service)(nil))
	for i := 0; i < service.NumMethod(); i++ {
		name := service.Method(i).Name
		if covered[name] == "" {
			t.Errorf("classify Service.%s and exercise it in the listing matrix if applicable", name)
		}
	}
}

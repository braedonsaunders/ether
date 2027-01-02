package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

// Every library with cached files is listed. A title in two of them counts for
// both and once in the total; the owner's own files are not cache.
func TestLibrariesCacheUse(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	old, recent, episode := core.MovieKey(101), core.MovieKey(102), core.EpisodeKey(201, 1, 2)
	for _, title := range []core.Title{
		{Key: old, Type: core.TypeMovie, Title: "Harbor Lights", Year: 1990, IDs: core.IDs{TMDB: 101}},
		{Key: recent, Type: core.TypeMovie, Title: "Winter Road", Year: 2020, IDs: core.IDs{TMDB: 102}},
		{Key: core.ShowKey(201), Type: core.TypeShow, Title: "Night Ferry", Year: 2015, IDs: core.IDs{TMDB: 201}},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	classics, err := a.libraries.Create(ctx, "Classics", core.TypeMovie, []core.LibraryExclusion{{
		Action: "show", MediaType: "movie", Match: "all",
		Rules: []core.CollectionRule{{Field: "year", Op: "lte", Value: json.RawMessage("1999")}},
	}}, "hide", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	books, err := a.libraries.UpsertPluginLibrary(ctx, "test.reader", "book", libraries.PluginLibraryDecl{Name: "Books"})
	if err != nil {
		t.Fatal(err)
	}
	recordings := plugins.MediaKindMeta{
		Key: "recorded", Label: "Recorded", Media: "video", Library: plugins.KindLibraryDecl{Name: "Recorded"},
		Levels: []plugins.KindLevel{{Key: "movie", Label: "Movie", Role: "item", Playable: true}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush},
	}
	recorded, err := a.pluginsRT.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{PluginID: "ether.test", Kind: recordings, Root: t.TempDir,
		Resolve: func(context.Context, core.KindItem) ([]core.PlayableSource, error) { return nil, core.ErrNotAvailable }})
	if err != nil {
		t.Fatal(err)
	}

	for id, key := range map[string]core.RatingKey{"a": old, "b": recent, "c": episode, "d": 0} {
		if err := a.cache.Put(id, 1, []byte(strings.Repeat("x", 1000))); err != nil {
			t.Fatal(err)
		}
		a.cache.RecordProvenance(core.CacheProvenance{ReleaseID: id, RatingKey: key})
	}
	if _, err := a.mediaFiles.Namespace(books.Key, blobcache.Quota{}).Put(ctx, "one.epub", strings.NewReader("pages"), 5); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	(&librariesConsole{app: a}).handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/cache", nil))
	var got librariesCacheUse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body, err)
	}
	perStream := (got.Used - 5) / 4 // what a cached block takes on disk
	used := map[core.LibraryID]int64{}
	for _, use := range got.Libraries {
		used[use.LibraryID] = use.Used
		if use.LibraryID == classics.ID && use.Name != classics.Name {
			t.Errorf("library name = %q, want %q", use.Name, classics.Name)
		}
		if (use.Files != nil) != (use.LibraryID == books.ID) {
			t.Fatalf("library %d has limits of its own: %+v", use.LibraryID, use.Files)
		}
	}
	want := map[core.LibraryID]int64{core.LibraryMovies: 2 * perStream, core.LibraryShows: perStream, classics.ID: perStream, books.ID: 5}
	for id, bytes := range want {
		if used[id] != bytes {
			t.Errorf("library %d uses %d, want %d", id, used[id], bytes)
		}
	}
	if _, listed := used[recorded.ID]; listed || perStream == 0 || got.Other != perStream {
		t.Fatalf("recordings listed=%v, %s", listed, w.Body)
	}

	// A failed file cache must not hide the libraries with known stream usage.
	partial := &App{libraries: a.libraries, cache: a.cache, libProfiles: a.libProfiles}
	partial.consoleServices.once.Do(func() { partial.consoleServices.err = core.ErrNotAvailable })
	w = httptest.NewRecorder()
	(&librariesConsole{app: partial}).handleCacheUse(w, httptest.NewRequest(http.MethodGet, "/cache", nil))
	var incomplete librariesCacheUse
	if err := json.Unmarshal(w.Body.Bytes(), &incomplete); err != nil || w.Code != http.StatusOK || !incomplete.Reading {
		t.Fatal(w.Code, w.Body, err)
	}
	for _, use := range incomplete.Libraries {
		if use.LibraryID == classics.ID && use.Used == perStream {
			return
		}
	}
	t.Fatalf("missing stream usage with file cache offline: %s", w.Body)
}

// One page open can check each catalogue filter in a batch. Looking up
// individual releases, including plugin titles, would exceed this budget.
func TestLibrariesCacheUseBatched(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	const filters, titles = 100, 256
	for i := range filters {
		if _, err := a.libraries.Create(ctx, fmt.Sprintf("Shelf %d", i), core.TypeMovie, nil, "show", core.Presentations{}); err != nil {
			t.Fatal(err)
		}
	}
	const plugin = "test.reader"
	books, err := a.libraries.UpsertPluginLibrary(ctx, plugin, "book", libraries.PluginLibraryDecl{Name: "Books"})
	if err != nil {
		t.Fatal(err)
	}
	items := a.pluginsRT.pluginitems
	decl := plugins.MediaKindMeta{Key: "book", Label: "Books", Media: "book", Library: plugins.KindLibraryDecl{Name: "Books"},
		Levels: []plugins.KindLevel{{Key: "book", Label: "Book", Playable: true}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPush}}
	if _, err := items.UpsertKind(ctx, plugin, books.ID, decl, false); err != nil {
		t.Fatal(err)
	}
	var data []core.KindItem
	var ids []string
	for i := range titles {
		id := fmt.Sprintf("book-%d", i)
		ids = append(ids, id)
		data = append(data, core.KindItem{ID: id, Title: id, Level: "book", Playable: true})
	}
	if _, err := items.UpsertItems(ctx, plugin, decl.Key, data); err != nil {
		t.Fatal(err)
	}
	stored, err := items.KindItemsByID(ctx, plugin, decl.Key, ids)
	if err != nil || len(stored) != titles {
		t.Fatal(len(stored), err)
	}
	for i, book := range stored {
		movie := core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", i), IDs: core.IDs{TMDB: int64(i + 1)}}
		if err := a.catalog.UpsertTitle(ctx, movie, true); err != nil {
			t.Fatal(err)
		}
		for _, key := range []core.RatingKey{book.Key, movie.Key} {
			id := fmt.Sprint(key)
			if err := a.cache.Put(id, 1, []byte("data")); err != nil {
				t.Fatal(err)
			}
			a.cache.RecordProvenance(core.CacheProvenance{ReleaseID: id, RatingKey: key})
		}
	}
	ctx, stats := store.WithQueryStats(ctx)
	w := httptest.NewRecorder()
	(&librariesConsole{app: a}).handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/cache", nil))
	var got librariesCacheUse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body, err)
	}
	t.Logf("%d libraries, %d releases, %d queries", len(got.Libraries), 2*titles, stats.Queries())
	if stats.Queries() > filters+20 {
		t.Errorf("cache page used %d queries, want at most %d", stats.Queries(), filters+20)
	}
	if len(got.Libraries) < filters+3 || got.Used == 0 || got.Other != 0 {
		t.Fatalf("got %d libraries, %d bytes used, %d unassigned", len(got.Libraries), got.Used, got.Other)
	}
	for _, row := range got.Libraries {
		if (row.LibraryID == books.ID || row.LibraryID == core.LibraryMovies) && row.Used != got.Used/2 {
			t.Errorf("library %d used %d, want %d", row.LibraryID, row.Used, got.Used/2)
		}
	}
}

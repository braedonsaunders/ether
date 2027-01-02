package app

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Jellyfin and Emby find what a plugin's library holds by its name, whatever it holds: books,
// and albums that are themselves what is played, also when they ask for songs only. Whoever
// asks for films gets the film alone, and an age limit holds.
func TestJellyfinAndEmbyFindAPluginsBooksAndAlbumsByName(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppIn(t, t.TempDir(), true, Options{fixtureDisablePluginWriteChunkBudget: true}, nil)
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Harbour Lights",
		ContentRating: "PG", Year: 2005, Released: time.Date(2005, 1, 1, 0, 0, 0, 0, time.UTC)}, true); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "limited", "fixture-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	limited, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	limited.MaxContentRating = "PG"
	if err := a.users.UpdateUser(ctx, *limited); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []struct{ key, declared, title string }{
		{"book", `"media": "book", "levels": [{"key": "book", "label": "Book", "role": "book", "playable": true}],
			"present": {"mediaBrowser": {"collectionType": "books", "itemTypes": {"book": "Book"}}}`, "Harbour Tales"},
		{"album", `"media": "music", "levels": [{"key": "album", "label": "Album", "playable": true}],
			"present": {"plex": {"base": "artist"}, "mediaBrowser": {"collectionType": "music", "itemTypes": {"album": "MusicAlbum"}}}`, "Harbour Songs"},
	} {
		id := "community.example." + kind.key
		preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio",
			Files: map[string][]byte{"dist/plugin.js": []byte(`function handle(req) { return {status: 200, body: {status: "ok"}}; }`)},
			Manifest: fmt.Appendf(nil, `{"id": %q, "version": "1.0.0", "name": "Library of %s", "description": "For a search",
				"ether": {"protocol": 1, "kind": "content", "summary": "For a search",
					"settings": {"fields": [{"key": "globalSearch", "kind": "bool", "label": "Include in global search", "default": true}]},
					"search": {"globalSetting": "globalSearch"},
					"runtime": {"kind": "hosted", "entry": "dist/plugin.js"},
					"capabilities": ["catalog_provider", "kind_resolver"],
					"contributes": {"mediaKinds": [{"key": %q, "label": "Items", "library": {"name": "Library of %s"}, %s,
						"fields": [{"key": "contentRating", "type": "string", "label": "Rating", "indexed": true}],
						"browse": {"search": true}, "sync": {"mode": "push"}}]}}}`, id, kind.key, kind.key, kind.key, kind.declared)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, kind.key, []core.KindItem{
			{ID: "one", Level: kind.key, Title: kind.title, Playable: true, Year: 2001, Released: 1704067200, Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(`"PG"`)}},
			{ID: "two", Level: kind.key, Title: kind.title + " Uncut", Playable: true, Year: 2001, Released: 1704067200, Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(`"R"`)}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	const film, album, song, book = "Harbour Lights Movie", "Harbour Songs MusicAlbum", "Harbour Songs Audio", "Harbour Tales Book"
	const uncutAlbum, uncutSong, uncutBook = "Harbour Songs Uncut MusicAlbum", "Harbour Songs Uncut Audio", "Harbour Tales Uncut Book"
	for _, viewer := range []*core.User{owner, limited} {
		ask := mountApps(t, a, viewer)
		for _, app := range []string{"jellyfin", "emby"} {
			for _, tt := range []struct {
				types         string
				limited, more []string // more is what the age limit hides
			}{
				{"", []string{film, album, book}, []string{uncutAlbum, uncutBook}},
				{"Book", []string{book}, []string{uncutBook}},
				{"MusicAlbum", []string{album}, []string{uncutAlbum}},
				{"Audio", []string{song}, []string{uncutSong}},
				{"Audio,Series,Episode", []string{song}, []string{uncutSong}},
				{"Audio,MusicAlbum", []string{album}, []string{uncutAlbum}},
				{"Movie,Series,Episode", []string{film}, nil},
			} {
				want := slices.Clone(tt.limited)
				if viewer == owner {
					want = append(want, tt.more...)
				}
				slices.Sort(want)
				code, body := ask(app, "GET", "/Items?Recursive=true&Limit=30&SearchTerm=harbour&IncludeItemTypes="+url.QueryEscape(tt.types), "")
				var page struct {
					Items            []struct{ Name, Type string }
					TotalRecordCount int
				}
				if err := json.Unmarshal([]byte(body), &page); code != 200 || err != nil {
					t.Fatalf("%s, %q: %d %v %.300s", app, tt.types, code, err, body)
				}
				var got []string
				for _, item := range page.Items {
					got = append(got, item.Name+" "+item.Type)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) || page.TotalRecordCount != len(want) {
					t.Errorf("%s asks for %q, owner %v, and finds %q of %d, want %q", app, tt.types, viewer == owner, got, page.TotalRecordCount, want)
				}
			}
		}
	}
}

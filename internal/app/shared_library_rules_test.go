package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/libraries"
)

// A viewer with a list of libraries and an owner's rule by genre, over films and series
// from the catalogue, a folder, Radarr or Sonarr and an Xtream source. A title the rule
// lets through is listed, found and starts everywhere, one it hides nowhere. One without
// details yet can't be judged: no list and no search has it, and only the owner's own
// file of it opens, as it did before the lists became strict.
func TestLibraryRulesOverEveryKindOfLibrary(t *testing.T) {
	w := newStartWorld(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := w.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	type entry struct {
		name     string
		facts    string         // "fine", "hidden" or "unknown": what the rule can say of it
		key, top core.RatingKey // what starts, and what is listed
		lib      core.LibraryID
	}
	var entries []entry
	n := int64(9300)
	libs := []core.LibraryID{core.LibraryMovies, core.LibraryShows}
	for _, from := range []string{"catalogue", "folder", "arr", "iptv"} {
		for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			var here []entry
			for _, genre := range []string{"", "Drama", "Horror"} {
				n++
				facts := map[string]string{"": "unknown", "Drama": "fine", "Horror": "hidden"}[genre]
				e := entry{facts: facts, name: strings.ToUpper(from[:1]) + from[1:] + string(kind) + facts, key: core.MovieKey(n)}
				e.top = e.key
				if kind == core.TypeShow {
					e.top, e.key = core.ShowKey(n), core.EpisodeKey(n, 1, 1)
				}
				w.title(e.top, e.name, genre)
				if e.top != e.key {
					w.title(e.key, "Pilot", "")
				}
				here = append(here, e)
			}
			lib := core.LibraryMovies
			if kind == core.TypeShow {
				lib = core.LibraryShows
			}
			switch from {
			case "folder":
				lib = w.folder("Folder "+string(kind), kind, here[0].key, here[1].key, here[2].key)
			case "arr", "iptv":
				source := from + ":" + string(kind)
				made, err := w.libraries.Create(ctx, from+" "+string(kind), kind, nil, "show", libraries.DefaultCataloguePresentations(kind), libraries.WithCatalogueSources([]string{source}))
				if err != nil {
					t.Fatal(err)
				}
				lib = made.ID
				for i, e := range here {
					exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, source, int64(e.top))
					if from == "arr" {
						exec(`INSERT INTO arr_downloaded_titles(source_id,arr_id,key,kind) VALUES(?,?,?,?)`, source, i+1, int64(e.top), string(kind))
					}
				}
			}
			for _, e := range here {
				e.lib = lib
				entries = append(entries, e)
			}
			if from != "catalogue" {
				libs = append(libs, lib)
			}
		}
	}
	w.publishLibrarySections()
	for _, e := range entries {
		w.siloPage(e.key)
	}
	siloLibs := map[string]string{}
	_, body := w.call(http.MethodGet, "/silo/api/v2/user/libraries", "", w.siloHeaders())
	var known struct{ Items []struct{ ID, Name string } }
	if err := json.Unmarshal([]byte(body), &known); err != nil {
		t.Fatal(err)
	}
	for _, lib := range known.Items {
		siloLibs[lib.Name] = lib.ID
	}
	for _, e := range entries {
		w.asked++
		if _, body := w.call("POST", "/vela/v0/search", fmt.Sprintf(`{"idempotencyKey":"n%d","query":%q,"mode":"fast","limit":10}`, w.asked, e.name), w.vela()); !strings.Contains(body, `"name":"`+e.name+`"`) {
			t.Errorf("%s: not found before there is a rule", e.name)
		}
	}
	if err := w.catalog.SetLibraryPolicies(ctx, catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{hideGenre("movie", "Horror")}, ShowRules: []core.LibraryExclusion{hideGenre("show", "Horror")}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{w.viewer.ID, w.plexID} {
		viewer, err := w.users.ActiveUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		viewer.AllowedLibraries = libs
		if err := w.users.UpdateUser(ctx, *viewer); err != nil {
			t.Fatal(err)
		}
	}
	plex := map[string]string{"X-Plex-Token": startPlexToken, "X-Plex-Client-Identifier": "dev-plex", "X-Plex-Product": "Plex Web", "Accept": "application/json"}
	stremio := w.tokens["stremio"]
	all, err := w.libraries.ListCurrent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := map[core.LibraryID]string{}
	for _, lib := range all {
		names[lib.ID] = lib.Name
	}
	// What a folder's title without details still opens.
	unjudged := map[string]bool{"Foldermovieunknown Plex title": true, "Foldermovieunknown Jellyfin title": true, "Foldermovieunknown Vela title": true}
	for _, by := range []string{"Vela", "Vela, the next one", startDisc, "Silo", "Stremio, by Ether's own id", "Stremio in a browser"} {
		unjudged["Foldershowunknown start: "+by] = true
	}
	check := func(e entry, what string, got bool, code int) {
		t.Helper()
		want := e.facts == "fine" || unjudged[e.name+" "+what] || e.name == "Foldermovieunknown" && strings.HasPrefix(what, "start: ")
		if got != want {
			t.Errorf("%s, %s: %v, want %v (%d)", e.name, what, got, want, code)
		}
	}
	for _, e := range entries {
		guid, _ := ids.GUID(ids.View, int64(e.lib))
		q := url.QueryEscape(e.name)
		kind := map[core.KeyKind]string{core.KindMovie: "movie", core.KindShow: "series"}[e.top.Kind()]
		w.asked++
		for _, page := range []struct {
			name, method, path, body string
			headers                  map[string]string
		}{
			{"Plex page", "GET", fmt.Sprintf("/library/sections/%d/all", e.lib), "", plex},
			{"Plex title", "GET", "/library/metadata/" + e.top.String(), "", plex},
			{"Plex search", "GET", "/hubs/search?query=" + q, "", plex},
			{"Plex search in it", "GET", fmt.Sprintf("/library/sections/%d/search?query=%s", e.lib, q), "", plex},
			{"Jellyfin page", "GET", "/jellyfin/Items?ParentId=" + guid, "", w.jellyfinHeaders()},
			{"Jellyfin title", "GET", "/jellyfin/Items/" + ids.RatingKeyGUID(e.top), "", w.jellyfinHeaders()},
			{"Jellyfin search", "GET", "/jellyfin/Items?Recursive=true&SearchTerm=" + q, "", w.jellyfinHeaders()},
			{"Jellyfin search in it", "GET", "/jellyfin/Items?ParentId=" + guid + "&Recursive=true&SearchTerm=" + q, "", w.jellyfinHeaders()},
			{"Vela page", "GET", fmt.Sprintf("/vela/v0/libraries/%d/items", e.lib), "", w.vela()},
			{"Vela title", "GET", "/vela/v0/titles/" + ids.RatingKeyGUID(e.top), "", w.vela()},
			{"Vela search", "POST", "/vela/v0/search", fmt.Sprintf(`{"idempotencyKey":"s%d","query":%q,"mode":"fast","limit":10}`, w.asked, e.name), w.vela()},
			{"Vela search in it", "POST", "/vela/v0/search", fmt.Sprintf(`{"idempotencyKey":"l%d","query":%q,"mode":"fast","library":"%d","limit":10}`, w.asked, e.name, e.lib), w.vela()},
			{"Silo page", "GET", "/silo/api/v2/catalog?library_id=" + siloLibs[names[e.lib]], "", w.siloHeaders()},
			{"Silo search", "GET", "/silo/api/v2/catalog?q=" + q, "", w.siloHeaders()},
			{"Silo search in it", "GET", "/silo/api/v2/catalog?library_id=" + siloLibs[names[e.lib]] + "&q=" + q, "", w.siloHeaders()},
			{"Stremio page", "GET", fmt.Sprintf("/stremio/%s/catalog/%s/ether-lib-%d.json", stremio, kind, e.lib), "", nil},
			{"Stremio search", "GET", fmt.Sprintf("/stremio/%s/catalog/%s/ether-%s/search=%s.json", stremio, kind, map[string]string{"movie": "movies", "series": "series"}[kind], q), "", nil},
		} {
			code, body := w.call(page.method, page.path, page.body, page.headers)
			// The question itself comes back in some answers.
			there := strings.Contains(body, `"`+e.name+`"`) && (!strings.Contains(page.name, "search") || strings.Count(body, e.name) > strings.Count(body, `"query":"`+e.name))
			check(e, page.name, there, code)
			if code >= 500 {
				t.Errorf("%s, %s: %d", e.name, page.name, code)
			}
		}
		for _, by := range w.ways(nil) {
			if by.name == "a link from before" || by.films && e.key != e.top {
				continue
			}
			code, _ := by.start(e.key)
			check(e, "start: "+by.name, code < 400 || by.name == startDisc && code != http.StatusNotFound, code)
		}
	}
}

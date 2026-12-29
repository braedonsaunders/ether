package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer's page of a plugin library is read by one query that holds all their limits. It
// shows the titles that judging each title by itself lets in, in the same order and with
// the same total, in every app.
func TestPluginLibraryPageShowsWhatEachTitleAllows(t *testing.T) {
	ctx := t.Context()
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	a := setupTestApp(t, true)
	const plugin = "ether.mixed"
	fields := []plugins.KindField{{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true},
		{Key: "genre", Type: "string", Label: "Genre", Indexed: true}, {Key: "studio", Type: "string", Label: "Studio", Indexed: true}}
	kinds := dvrKinds()
	var libs []core.Library
	root := t.TempDir()
	for i, name := range []string{"Series", "Films"} {
		kinds[i].Key, kinds[i].Label, kinds[i].Library.Name = []string{"series", "film"}[i], name, name
		kinds[i].Fields = append(slices.Clone(fields), plugins.KindField{Key: "duration", Type: "duration", Label: "Duration"})
		lib, err := a.pluginsRT.kindCatalog.RegisterHostKind(ctx, adapters.HostKind{PluginID: plugin, Kind: kinds[i], Root: func() string { return root }, Resolve: dvrResolve})
		if err != nil {
			t.Fatal(err)
		}
		libs = append(libs, lib)
	}
	ratings, genres, studios := []string{"", "G", "PG-13", "TV-14", "R", "TV-MA", "Unrated"}, []string{"", "Drama", "Horror"}, []string{"", "Quiet"}
	values := func(n int) map[string]json.RawMessage {
		out := map[string]json.RawMessage{}
		for key, value := range map[string]string{"contentRating": ratings[n%len(ratings)], "genre": genres[n%len(genres)], "studio": studios[n%len(studios)]} {
			if value != "" {
				out[key], _ = json.Marshal(value)
			}
		}
		return out
	}
	var films, series []core.KindItem
	for n := range 84 {
		released := int64(1_500_000_000 + n*86_400)
		if n%12 == 11 {
			released = 0
		} else if n%12 == 10 {
			released = 9_000_000_000
		}
		films = append(films, core.KindItem{ID: fmt.Sprintf("f%02d", n), Level: "movie", Title: fmt.Sprintf("Film %02d", (n*5)%84), Released: released, AddedAt: int64(1_600_000_000 + n%9), Playable: true, Fields: values(n)})
	}
	for n := range 21 {
		show := fmt.Sprintf("s%02d", n)
		series = append(series, core.KindItem{ID: show, Level: "show", Title: fmt.Sprintf("Show %02d", (n*5)%21), Released: 1_500_000_000, Fields: values(n)},
			core.KindItem{ID: show + "-1", Level: "season", ParentID: show, Index: 1, Title: "Season " + show})
		for e := range 2 {
			item := core.KindItem{ID: fmt.Sprintf("%s-e%d", show, e), Level: "episode", ParentID: show + "-1", Index: e + 1, Title: fmt.Sprintf("Part %s %d", show, e), Released: 1_500_000_000 + int64(n), Playable: true}
			if e == 1 {
				item.Fields = values(n + 3)
			}
			series = append(series, item)
		}
	}
	for i, items := range [][]core.KindItem{series, films} {
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, plugin, kinds[i].Key, items); err != nil {
			t.Fatal(err)
		}
	}
	for n, id := range []string{"f01", "f02", "f05", "f08", "f13", "s01", "s02", "s08", "s15"} {
		kind := map[byte]string{'f': "film", 's': "series"}[id[0]]
		item, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, plugin, kind, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)`, item.Key, []string{"family", "hidden"}[n%2]); err != nil {
			t.Fatal(err)
		}
	}
	// A label is an owner's collection of that name, too. A season and an episode belong to
	// their show's; one put into a collection alone doesn't count by itself.
	for i, members := range [][]string{{"f20", "s03", "s04-e0"}, {"f23", "s06", "s09-e0"}} {
		spec := int64(900 + i)
		if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json,owner_user_id,builtin) VALUES(?,?,0,0)`, spec, fmt.Sprintf(`{"name":%q}`, []string{"Hidden", "Family"}[i])); err != nil {
			t.Fatal(err)
		}
		for pos, id := range members {
			kind := map[byte]string{'f': "film", 's': "series"}[id[0]]
			item, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, plugin, kind, id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(?,?,?,1)`, spec, pos, item.Key); err != nil {
				t.Fatal(err)
			}
		}
	}
	viewers := []struct {
		name, rating, share string
		blocked             []string
		hidden              string
	}{
		{name: "no limits"},
		{name: "age", rating: "TV-14"},
		{name: "label", share: `{"filterMovies":"label=family","filterTelevision":"label=family","hasSettings":true}`},
		{name: "not a label", share: `{"filterMovies":"label!=hidden","filterTelevision":"label!=hidden","hasSettings":true}`},
		{name: "share rating", share: `{"filterMovies":"contentRating!=R","filterTelevision":"contentRating!=TV-MA","hasSettings":true}`},
		{name: "share ratings only", share: `{"filterMovies":"contentRating=G%2CPG-13","filterTelevision":"contentRating=TV-14","hasSettings":true}`},
		{name: "genre", blocked: []string{"horror"}},
		{name: "own rule", hidden: "Quiet"},
		{name: "all", rating: "TV-14", share: `{"filterMovies":"contentRating!=R|label=family","filterTelevision":"contentRating!=TV-MA|label!=hidden","hasSettings":true}`, blocked: []string{"horror"}, hidden: "Quiet"},
	}
	for i, viewer := range viewers {
		id := int64(i + 10)
		if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,username,is_owner,active,max_content_rating,created_at,updated_at) VALUES(?,?,?,0,1,?,0,0)`, id, 100+id, viewer.name, viewer.rating); err != nil {
			t.Fatal(err)
		}
		if viewer.share != "" {
			if _, err := a.db.ExecContext(ctx, `INSERT INTO auth_plex_defaults(user_id,plex_id,payload,updated_at) VALUES(?,?,?,0)`, id, 100+id, viewer.share); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	differ := 0
	for i, limits := range viewers {
		id := int64(i + 10)
		if len(limits.blocked) > 0 {
			if err := a.safety.Put(ctx, id, safety.Policy{BlockedGenres: limits.blocked}); err != nil {
				t.Fatal(err)
			}
		}
		if limits.hidden != "" {
			value, _ := json.Marshal(limits.hidden)
			if err := a.catalog.PutViewerRules(ctx, id, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{{
				Action: "hide", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "studio", Op: "is", Value: value}}}}}); err != nil {
				t.Fatal(err)
			}
		}
		viewer, err := a.users.PolicyUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, protocol := range []core.Protocol{"vela", "jellyfin", "emby", "plex", "silo"} {
			exp, err := a.newSurfaceExperience(protocol)
			if err != nil {
				t.Fatal(err)
			}
			for _, lib := range libs {
				levels := []string{""}
				if lib.KindKey == "series" {
					levels = []string{"", "show", "season", "episode"}
				}
				for _, level := range levels {
					for _, q := range []frontend.ItemQuery{{}, {Sort: core.SortAdded, Desc: true}, {Sort: core.SortReleased, Desc: true}, {Sort: core.SortTitle, Desc: true}, {MediaBrowserTypes: true, Sort: core.SortTitle}} {
						q.Level, q.Limit = level, 500
						each := q
						each.PluginScanLimit = 1 << 30 // judged title by title
						read := func(q frontend.ItemQuery) (keys []string, page core.Page) {
							t.Helper()
							ctx := ctx
							if protocol == "plex" && q.PluginScanLimit == 0 {
								ctx = core.WithExactListingTotal(ctx)
							}
							page, err := exp.LibraryItems(ctx, viewer, core.Device{ID: "tv"}, strconv.FormatInt(int64(lib.ID), 10), q)
							if err != nil {
								t.Fatalf("%s, %s, %s %q: %v", limits.name, protocol, lib.Name, level, err)
							}
							for _, item := range page.Items {
								keys = append(keys, item.Key.String()+" "+item.Title)
							}
							return keys, page
						}
						want, all := read(each)
						// The show's collection counts, an episode's own doesn't: as for every title.
						for title, sees := range map[string]map[string]bool{"Part s03 0": {"not a label": false, "no limits": true}, "Part s04 0": {"not a label": true},
							"Part s06 0": {"label": true}, "Part s09 0": {"label": false}} {
							if see, ok := sees[limits.name]; ok && level == "episode" && see != slices.ContainsFunc(want, func(k string) bool { return strings.HasSuffix(k, title) }) {
								t.Errorf("%s, %s: %q is shown: %t", limits.name, protocol, title, !see)
							}
						}
						got, page := read(q)
						if !slices.Equal(got, want) || page.Total != all.Total {
							if differ++; differ < 12 {
								t.Errorf("%s, %s, %s %q by %s %t: %d of %d titles, judged one by one %d of %d\n more: %v\n less: %v", limits.name, protocol, lib.Name, level, q.Sort, q.Desc, len(got), page.Total, len(want), all.Total,
									slices.DeleteFunc(slices.Clone(got), func(k string) bool { return slices.Contains(want, k) }), slices.DeleteFunc(slices.Clone(want), func(k string) bool { return slices.Contains(got, k) }))
							}
						}
						if len(want) > 5 && protocol != "plex" {
							part := q
							part.Offset, part.Limit = 3, 2
							if got, _ := read(part); !slices.Equal(got, want[3:5]) {
								t.Errorf("%s, %s, %s %q by %s: from the fourth %v, want %v", limits.name, protocol, lib.Name, level, q.Sort, got, want[3:5])
							}
						}
					}
				}
			}
		}
	}
}

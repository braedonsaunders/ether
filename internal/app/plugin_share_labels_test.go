package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// A share's labels follow the show, for its seasons and episodes too. A page with an exact
// total comes from the store, and has what the look at each title by itself lets through.
func TestPluginPagesFollowTheSharesLabels(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	const id = "community.example.series"
	manifest := `{"id":"` + id + `","version":"1.0.0","name":"Series","ether":{"protocol":1,"kind":"content","summary":"Videos","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{"key":"series","label":"Series","media":"video","library":{"name":"Series"},
 "levels":[{"key":"show","label":"Show"},{"key":"season","label":"Season"},{"key":"episode","label":"Episode","playable":true}],"fields":[{"key":"genre","label":"Genre","type":"strings","indexed":true}],
 "browse":{"facets":["genre"],"sorts":["title"]},"present":{"vela":{"type":"shows"}},"sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	add := func(id, level, parent string) {
		items = append(items, core.KindItem{ID: id, Level: level, ParentID: parent, Title: id, Playable: level == "episode",
			Fields: map[string]json.RawMessage{"genre": json.RawMessage(`["` + id[:1] + `"]`)}})
	}
	// In the collection are the show A, and of B only one episode. C is beside them.
	for _, show := range []string{"A", "B", "C"} {
		add(show, "show", "")
		add(show+"-season", "season", show)
		add(show+"-one", "episode", show+"-season")
		add(show+"-two", "episode", show+"-season")
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "series", items); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json,members_plain) VALUES(901,'{"name":"Family"}',1)`); err != nil {
		t.Fatal(err)
	}
	var library core.LibraryID
	for pos, name := range []string{"A", "B-one"} {
		item, lib, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "series", name)
		if err != nil {
			t.Fatal(err)
		}
		library = lib
		if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(901,?,?,1)`, pos, int64(item.Key)); err != nil {
			t.Fatal(err)
		}
	}
	// An owner's tag stands on the show C and on one episode of A.
	for _, name := range []string{"C", "A-two"} {
		item, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "series", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, int64(item.Key)); err != nil {
			t.Fatal(err)
		}
	}
	// A collection can have a row that is no title. It stands for none.
	if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_specs(id,spec_json,members_plain) VALUES(902,'{"name":"Nobody"}',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(902,0,0,1)`); err != nil {
		t.Fatal(err)
	}
	a.frontends.publishLibrarySections()
	svc, view, device := a.frontends.designerExperience.Service, fmt.Sprint(library), core.Device{ID: "tv"}
	plexID := int64(810)
	for _, tc := range []struct {
		filter                   string
		shows, seasons, episodes []string
	}{
		{"label=Family", []string{"A"}, []string{"A-season"}, []string{"A-one", "A-two"}},
		{"label!=Family", []string{"B", "C"}, []string{"B-season", "C-season"}, []string{"B-one", "B-two", "C-one", "C-two"}},
		{"label!=Hidden", []string{"A", "B"}, []string{"A-season", "B-season"}, []string{"A-one", "B-one", "B-two"}},
		// No title has this label.
		{"label=Nobody", nil, nil, nil},
		{"label!=Nobody", []string{"A", "B", "C"}, []string{"A-season", "B-season", "C-season"}, []string{"A-one", "A-two", "B-one", "B-two", "C-one", "C-two"}},
	} {
		plexID++
		if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: plexID, Username: fmt.Sprint("friend", plexID), Token: fmt.Sprint("token", plexID), AllLibs: true,
			Share: plextv.ShareDefaults{FilterMovies: tc.filter, FilterTelevision: tc.filter, HasSettings: true}}}); err != nil {
			t.Fatal(err)
		}
		viewer := a.users.ActivePlexUserByPlexID(plexID)
		if viewer == nil {
			t.Fatal("no viewer")
		}
		var genres []string
		buckets, err := svc.LibraryFacetBuckets(ctx, viewer, device, view, "genre")
		if err != nil {
			t.Fatal(err)
		}
		for _, bucket := range buckets {
			genres = append(genres, bucket.Label)
		}
		if !slices.Equal(genres, tc.shows) {
			t.Errorf("%s: the genres are %q, want those of %q", tc.filter, genres, tc.shows)
		}
		for level, want := range map[string][]string{"show": tc.shows, "season": tc.seasons, "episode": tc.episodes} {
			names := func(ctx context.Context, limit int) []string {
				page, err := svc.LibraryItems(ctx, viewer, device, view, frontend.ItemQuery{Level: level, Sort: core.SortTitle, Limit: limit})
				if err != nil {
					t.Fatal(tc.filter, level, err)
				}
				var out []string
				for _, title := range page.Items {
					out = append(out, title.Title)
				}
				if page.Total != len(out) {
					t.Errorf("%s: total of %ss %d for %q", tc.filter, level, page.Total, out)
				}
				return out
			}
			each, page, exact := names(ctx, 0), names(ctx, 50), names(core.WithExactListingTotal(ctx), 50)
			if !slices.Equal(each, want) || !slices.Equal(page, want) || !slices.Equal(exact, want) {
				t.Errorf("%s: %ss are %q each by itself, %q as a page, %q with an exact total, want %q", tc.filter, level, each, page, exact, want)
			}
		}
	}
}

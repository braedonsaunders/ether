package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// The values and counts of a plugin library's filters are those of the items a viewer may
// see: their own rules and their rating limit count as they do in the list.
func TestPluginFacetsFollowTheViewersRules(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := local.CreateViewer(ctx, "guest", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	const id = "community.example.lessons"
	manifest := `{"id":"` + id + `","version":"1.0.0","name":"Lessons","ether":{"protocol":1,"kind":"content","summary":"Videos","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{"key":"clip","label":"Clips","media":"video","library":{"name":"Lessons"},
 "levels":[{"key":"video","label":"Video","playable":true}],"fields":[{"key":"tags","label":"Tags","type":"strings","indexed":true},{"key":"teacher","label":"Teacher","type":"people","indexed":true},
 {"key":"room","label":"Room","type":"int","indexed":true}],"browse":{"facets":["tags","teacher","room"]},"present":{"vela":{"type":"movies"}},"sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	item := func(id, teacher string, room int, tags ...string) core.KindItem {
		list, _ := json.Marshal(tags)
		return core.KindItem{ID: id, Level: "video", Title: id, Playable: true, Fields: map[string]json.RawMessage{
			"tags": list, "teacher": json.RawMessage(fmt.Sprintf(`["%s"]`, teacher)), "room": json.RawMessage(fmt.Sprint(room))}}
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "clip", []core.KindItem{
		item("a", "Ada", 1, "Yoga", "Calm"), item("b", "Ada", 1, "Yoga"), item("c", "Ben", 2, "Boxing", "Calm"), item("d", "Ben", 2, "Boxing"),
	}); err != nil {
		t.Fatal(err)
	}
	_, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "clip", "a")
	if err != nil {
		t.Fatal(err)
	}
	a.frontends.publishLibrarySections()
	if err := a.catalog.PutViewerRules(ctx, guest, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: []core.LibraryExclusion{
		{Action: "hide", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "genre", Op: "in", Value: json.RawMessage(`["Boxing"]`)}}},
	}}); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.PolicyUser(ctx, guest)
	if err != nil {
		t.Fatal(err)
	}
	svc, view, device := a.frontends.designerExperience.Service, fmt.Sprint(library), core.Device{ID: "tv"}
	for _, tc := range []struct {
		name                       string
		viewer                     *core.Viewer
		tags, teachers, rooms, all []string
	}{
		{"owner", owner, []string{"Boxing 2", "Calm 2", "Yoga 2"}, []string{"Ada 2", "Ben 2"}, []string{"1 2", "2 2"}, []string{"a", "b", "c", "d"}},
		{"guest", viewer, []string{"Calm 1", "Yoga 2"}, []string{"Ada 2"}, []string{"1 2"}, []string{"a", "b"}},
	} {
		page, err := svc.LibraryItems(ctx, tc.viewer, device, view, frontend.ItemQuery{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var listed []string
		for _, title := range page.Items {
			listed = append(listed, title.Title)
		}
		slices.Sort(listed)
		if !slices.Equal(listed, tc.all) {
			t.Errorf("%s: the list has %q, want %q", tc.name, listed, tc.all)
		}
		for field, want := range map[string][]string{"tags": tc.tags, "teacher": tc.teachers, "room": tc.rooms} {
			buckets, err := svc.LibraryFacetBuckets(ctx, tc.viewer, device, view, field)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, b := range buckets {
				got = append(got, fmt.Sprint(b.Label, " ", b.Count))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: %s are %q, want %q", tc.name, field, got, want)
			}
			if field == "teacher" {
				continue
			}
			collections, err := svc.LibraryFacetCollections(ctx, tc.viewer, device, view, field, "name", frontend.PageQuery{Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			got = nil
			for _, c := range collections.Items {
				got = append(got, fmt.Sprint(c.Name, " ", c.ItemCount))
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s: the collections of %s are %q, want %q", tc.name, field, got, want)
			}
		}
		people, err := svc.LibraryFacetPeople(ctx, tc.viewer, device, view, "teacher", "name", frontend.PageQuery{Limit: 10})
		if err != nil || len(people.Items) != len(tc.teachers) {
			t.Errorf("%s: %d people, want %q, %v", tc.name, len(people.Items), tc.teachers, err)
		}
		values, err := svc.Facets(ctx, tc.viewer, device, view, "genre")
		if err != nil || len(values) != len(tc.tags) {
			t.Errorf("%s: genres %+v, want %q, %v", tc.name, values, tc.tags, err)
		}
	}
}

// A page of a plugin library comes from the store, with a viewer's rules as one
// condition. It has the items, their order and the total of the whole list, which judges
// each item by itself.
func TestPluginPagesFollowTheViewersRules(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	guest, err := local.CreateViewer(ctx, "guest", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	const id = "community.example.lessons"
	manifest := `{"id":"` + id + `","version":"1.0.0","name":"Lessons","ether":{"protocol":1,"kind":"content","summary":"Videos","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{"key":"clip","label":"Clips","media":"video","library":{"name":"Lessons"},
 "levels":[{"key":"video","label":"Video","playable":true}],"fields":[{"key":"genre","label":"Genre","type":"strings","indexed":true},{"key":"studio","label":"Studio","type":"string","indexed":true},
 {"key":"contentRating","label":"Rating","type":"string","indexed":true}],"browse":{"facets":["genre"],"sorts":["title","year"]},"present":{"vela":{"type":"movies"}},"sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	genres, studios, ratings := []string{"Drama", "Comedy", "Horror", ""}, []string{"A24", "Pathe", ""}, []string{"G", "PG-13", "R", "TV-MA", ""}
	var items []core.KindItem
	for n := range 120 {
		fields := map[string]json.RawMessage{}
		if g := genres[n%len(genres)]; g != "" {
			list := []string{g}
			if n%7 == 0 {
				list = append(list, genres[(n+1)%3])
			}
			fields["genre"], _ = json.Marshal(list)
		}
		if v := studios[n%len(studios)]; v != "" {
			fields["studio"], _ = json.Marshal(v)
		}
		if v := ratings[n%len(ratings)]; v != "" {
			fields["contentRating"], _ = json.Marshal(v)
		}
		items = append(items, core.KindItem{ID: fmt.Sprintf("%03d", n), Level: "video", Title: fmt.Sprintf("Lesson %03d", (n*37)%120), Year: 1980 + n%45, Rating: float64(n % 10), Playable: true, Fields: fields})
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "clip", items); err != nil {
		t.Fatal(err)
	}
	_, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "clip", "000")
	if err != nil {
		t.Fatal(err)
	}
	a.frontends.publishLibrarySections()
	svc, view, device := a.frontends.designerExperience.Service, fmt.Sprint(library), core.Device{ID: "tv"}
	rule := func(field, op, value string) core.CollectionRule {
		return core.CollectionRule{Field: field, Op: op, Value: json.RawMessage(value)}
	}
	for _, tc := range []struct {
		name, otherwise, action, match string
		rules                          []core.CollectionRule
	}{
		{"hide a genre", "show", "hide", "all", []core.CollectionRule{rule("genre", "in", `["Horror"]`)}},
		{"hide a genre of a studio", "show", "hide", "all", []core.CollectionRule{rule("genre", "in", `["Drama"]`), rule("studio", "in", `["A24"]`)}},
		{"hide either", "show", "hide", "any", []core.CollectionRule{rule("genre", "is", `"Comedy"`), rule("year", "lte", `1999`)}},
		{"hide by rating", "show", "hide", "all", []core.CollectionRule{rule("contentRating", "gte", `"R"`)}},
		{"show only a genre", "hide", "show", "all", []core.CollectionRule{rule("genre", "in", `["Comedy"]`)}},
		{"show only some years", "hide", "show", "all", []core.CollectionRule{rule("year", "between", `[1990,1999]`)}},
		{"show only what is rated well", "hide", "show", "all", []core.CollectionRule{rule("rating", "gte", `7.5`)}},
		{"hide a language", "show", "hide", "all", []core.CollectionRule{rule("language", "is", `"fr"`)}},
	} {
		if err := a.catalog.PutViewerRules(ctx, guest, catalog.ViewerRules{Mode: "custom", VisibilityDefault: tc.otherwise, Exclusions: []core.LibraryExclusion{
			{Action: tc.action, MediaType: "mixed", Match: tc.match, Rules: tc.rules},
		}}); err != nil {
			t.Fatal(tc.name, err)
		}
		viewer, err := a.users.PolicyUser(ctx, guest)
		if err != nil {
			t.Fatal(err)
		}
		for _, sort := range []core.SortOrder{core.SortTitle, core.SortYear} {
			whole, err := svc.LibraryItems(ctx, viewer, device, view, frontend.ItemQuery{Sort: sort})
			if err != nil {
				t.Fatal(tc.name, err)
			}
			var got, want []string
			for _, title := range whole.Items {
				want = append(want, title.Title)
			}
			for offset := 0; ; offset += 7 {
				page, err := svc.LibraryItems(ctx, viewer, device, view, frontend.ItemQuery{Sort: sort, Offset: offset, Limit: 7})
				if err != nil {
					t.Fatal(tc.name, err)
				}
				if page.Total != len(want) || !page.TotalExact {
					t.Fatalf("%s: total %d (exact %v) at %d, want %d", tc.name, page.Total, page.TotalExact, offset, len(want))
				}
				for _, title := range page.Items {
					got = append(got, title.Title)
				}
				if len(page.Items) < 7 {
					break
				}
			}
			if !slices.Equal(got, want) || len(want) == len(items) && tc.name != "hide a language" {
				t.Errorf("%s by %s: pages %q, the whole list %q", tc.name, sort, got, want)
			}
		}
	}
}

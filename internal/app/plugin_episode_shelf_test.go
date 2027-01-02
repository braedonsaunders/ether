package app

import (
	"encoding/json"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPluginEpisodeShelfOnHome(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true, fixtureDisablePluginScheduler: true, fixtureDisablePluginWriteChunkBudget: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const pluginID = "community.example.episodes"
	const manifest = `{"id":"community.example.episodes","version":"1.0.0","name":"Episodes","adult":true,
 "ether":{"protocol":1,"kind":"content","summary":"Episode shelves","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{
 "key":"series","label":"Series","media":"video","library":{"name":"Series",
 "shelves":[{"key":"latest","label":"Latest episodes","level":"episode","sort":"released"}]},
 "levels":[{"key":"series","label":"Series","role":"series","container":true},{"key":"episode","label":"Episode","role":"episode","parent":"series","playable":true}],
 "fields":[{"key":"contentRating","type":"string","label":"Rating"}],
 "present":{"plex":{"base":"show"},"mediaBrowser":{"collectionType":"tvshows"},"vela":{"type":"shows"}},
 "sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest), Files: map[string][]byte{"dist/plugin.js": []byte("function handle(){return {status:200,body:{status:'ok'}}}")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	items := a.pluginsRT.pluginitems
	if _, err := items.UpsertItems(ctx, pluginID, "series", []core.KindItem{
		{ID: "parent", Level: "series", Title: "Parent", Fields: map[string]json.RawMessage{"contentRating": json.RawMessage(`"R"`)}},
		{ID: "child", Level: "episode", Title: "First episode", ParentID: "parent", Playable: true, Index: 1, Released: 1704067200},
	}); err != nil {
		t.Fatal(err)
	}
	_, lib, err := items.GetByExternal(ctx, pluginID, "series", "child")
	if err != nil {
		t.Fatal(err)
	}
	page, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Rows: []core.Row{{Name: "Latest episodes", Scope: core.RowScope{Libraries: []core.LibraryID{lib}}, Source: core.RowSource{Kind: personalize.SourceShelf, Params: map[string]string{"shelf": "latest"}}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: core.Audience{Mode: core.AudienceEveryone}}}}})
	if err != nil {
		t.Fatal(err)
	}
	a.publishViewerPluginShelfAdmission(ctx, owner.ID)
	a.frontends.publishLibrarySections()
	if err := store.DrainOnlineWork(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	check := func(label string, viewer *core.User, want bool) core.Title {
		t.Helper()
		got, err := a.personalize.PreviewPage(ctx, viewer, core.PageHome, core.PagePreviewRequest{Count: 12})
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range got.Rows {
			if row.RowID == page.Rows[0].ID && !row.Ghost && len(row.Items) > 0 {
				if !want || len(row.Items) != 1 || !row.Items[0].ShowKey.IsPluginKey() {
					t.Fatalf("%s: unexpected episode row", label)
				}
				return row.Items[0]
			}
		}
		if want {
			b, _ := json.Marshal(got)
			t.Fatalf("%s missing episode: %.1200s", label, b)
		}
		return core.Title{}
	}
	switchAdult := func(show bool) {
		if err := a.cfg.Update(func(c *config.Config) error { c.Plugins.ShowAdultContent = show; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	switchAdult(true)
	child := check("owner", owner, true)
	vis := frontend.Visibility{PluginParents: a.pluginParentsFor(designerProtocol)}
	checkParent := func(u *core.User, want bool) {
		t.Helper()
		if vis.Playable(ctx, u, &child) != want || vis.VisibleTitleMask(ctx, u, []core.Title{child})[0] != want {
			t.Fatalf("parent admission for viewer %v, want %v", u.ID, want)
		}
	}
	checkParent(owner, true)
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		library core.LibraryID
		rating  string
		want    bool
	}{
		{"granted", lib, "", true}, {"limited", lib, "PG", false}, {"unshared", core.LibraryShows, "", false},
	} {
		id, err := local.CreateViewer(ctx, tc.name, "fixture-secret-1")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		if err := a.users.UpdateUser(ctx, core.User{ID: id, AllowedLibraries: []core.LibraryID{tc.library}, MaxContentRating: tc.rating}); err != nil {
			t.Fatal(err)
		}
		a.publishViewerPluginShelfAdmission(ctx, id)
		u, err := a.users.PolicyUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		check(tc.name, u, tc.want)
		checkParent(u, tc.want)
	}
	switchAdult(false)
	check("adult disabled", owner, false)
	checkParent(owner, false)
	switchAdult(true)
	if err := items.DeleteItems(ctx, pluginID, "series", []string{"parent"}); err != nil {
		t.Fatal(err)
	}
	checkParent(owner, false)
}

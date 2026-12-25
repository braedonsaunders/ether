package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// A playlist's card has the picture of a member the viewer can still see, not of one its
// plugin has hidden. Where a hidden item is open it keeps its own.
func TestPlaylistCoverLeavesOutHiddenItems(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const id = "community.example.lessons"
	manifest := `{"id":"` + id + `","version":"1.0.0","name":"Lessons","ether":{"protocol":1,"kind":"content","summary":"Videos","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{"key":"clip","label":"Clips","media":"video","library":{"name":"Lessons"},
 "levels":[{"key":"video","label":"Video","playable":true}],"present":{"vela":{"type":"movies"}},"sync":{"mode":"push"}}]}}}`
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(manifest),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	put := func(name string, hidden bool) core.RatingKey {
		t.Helper()
		item := core.KindItem{ID: name, Level: "video", Title: name, Playable: true, Hidden: hidden, Art: []core.KindArtRef{{Role: "poster", URL: "https://images.example.test/" + name + ".jpg"}}}
		if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "clip", []core.KindItem{item}); err != nil {
			t.Fatal(err)
		}
		stored, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "clip", name)
		if err != nil {
			t.Fatal(err)
		}
		return stored.Key
	}
	first, second := put("first", false), put("second", false)
	a.frontends.publishLibrarySections()
	playlist, err := a.playlists.Create(ctx, owner.ID, "Later", []core.RatingKey{first, second})
	if err != nil {
		t.Fatal(err)
	}
	exp := a.frontends.designerExperience
	device := core.Device{ID: "tv"}
	poster := func(key core.RatingKey) string {
		t.Helper()
		page, err := exp.ItemArtworkPage(ctx, owner, device, []core.RatingKey{key})
		if err != nil {
			t.Fatal(err)
		}
		one, _, err := exp.ItemArtwork(ctx, owner, device, key)
		if err != nil {
			t.Fatal(err)
		}
		paths := [2]string{}
		for i, images := range [][]frontend.Image{page[key], one} {
			for _, image := range images {
				if image.Kind == frontend.ImagePoster {
					paths[i] = image.Path
				}
			}
		}
		if paths[0] != paths[1] {
			t.Errorf("a page has %q, alone it is %q", paths[0], paths[1])
		}
		return paths[0]
	}
	before, own := poster(playlist.Key), poster(first)
	put("first", true)
	after := poster(playlist.Key)
	if before == "" || after == "" || before == after {
		t.Errorf("the cover before %q, once its item is hidden %q", before, after)
	}
	if got := poster(first); got == "" || got != own {
		t.Errorf("the hidden item's own picture %q, before %q", got, own)
	}
	put("second", true)
	if got := poster(playlist.Key); got != "" {
		t.Errorf("a cover %q with nothing to see", got)
	}
}

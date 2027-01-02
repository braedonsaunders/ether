package app

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// Plex shows a library of audiobooks by albums, and each book is one, though the plugin calls
// it a book. A share's label holds there as well.
func TestPlexListsAPluginsAudiobooksAsAlbums(t *testing.T) {
	ctx := t.Context()
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	const id = "community.example.audiobooks"
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio",
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle() { return {status: 200, body: {status: "ok"}}; }`)},
		Manifest: []byte(`{"id":"` + id + `","version":"1.0.0","name":"Audiobooks","ether":{"protocol":1,"kind":"content","summary":"Audiobooks","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
 "capabilities":["catalog_provider","kind_resolver"],"contributes":{"mediaKinds":[{"key":"audiobook","label":"Audiobooks","media":"audiobook","library":{"name":"Audiobooks"},
 "levels":[{"key":"book","label":"Book","playable":true}],"browse":{"sorts":["title"]},
 "present":{"plex":{"base":"artist"},"mediaBrowser":{"collectionType":"books","itemTypes":{"book":"AudioBook"}}},"sync":{"mode":"push"}}]}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	var books []core.KindItem
	for _, name := range []string{"Harbour", "Mill", "Orchard"} {
		books = append(books, core.KindItem{ID: name, Level: "book", Title: name, Playable: true})
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, id, "audiobook", books); err != nil {
		t.Fatal(err)
	}
	item, library, err := a.pluginsRT.pluginitems.GetByExternal(ctx, id, "audiobook", "Mill")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'hidden')`, int64(item.Key)); err != nil {
		t.Fatal(err)
	}
	a.frontends.publishLibrarySections()

	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	code, body := mountApps(t, a, owner)("plex", "GET", fmt.Sprintf("/library/sections/%d/all?type=9&sort=titleSort&X-Plex-Container-Start=0&X-Plex-Container-Size=50", library), "")
	var answer struct {
		MediaContainer struct {
			TotalSize int
			Metadata  []struct{ Title, Type string }
		}
	}
	if err := json.Unmarshal([]byte(body), &answer); code != 200 || err != nil {
		t.Fatalf("%d %v %.300s", code, err, body)
	}
	var got []string
	for _, album := range answer.MediaContainer.Metadata {
		got = append(got, album.Title+" "+album.Type)
	}
	if want := []string{"Harbour album", "Mill album", "Orchard album"}; !slices.Equal(got, want) || answer.MediaContainer.TotalSize != len(want) {
		t.Errorf("the owner's albums in Plex are %q of %d, want %q", got, answer.MediaContainer.TotalSize, want)
	}

	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: 811, Username: "friend", Token: "token", AllLibs: true,
		Share: plextv.ShareDefaults{FilterMovies: "label!=Hidden", FilterTelevision: "label!=Hidden", HasSettings: true}}}); err != nil {
		t.Fatal(err)
	}
	plex, err := a.newSurfaceExperience("plex")
	if err != nil {
		t.Fatal(err)
	}
	page, err := plex.LibraryItems(core.WithExactListingTotal(ctx), a.users.ActivePlexUserByPlexID(811), core.Device{ID: "tv"}, fmt.Sprint(library),
		frontend.ItemQuery{Types: []core.MediaType{"album"}, Sort: core.SortTitle, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, book := range page.Items {
		got = append(got, book.Title)
	}
	if want := []string{"Harbour", "Orchard"}; !slices.Equal(got, want) || page.Total != len(want) {
		t.Errorf("the albums of a viewer who may not see one are %q of %d, want %q", got, page.Total, want)
	}
}

package app

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
)

// The channels that the owner marks in the console are everybody's favourites, as they
// were before each person had stars of their own, until somebody changes theirs. Then those
// they saw are their own list, and the change is all that is different.
func TestTheOwnersMarksAreEverybodysFavourites(t *testing.T) {
	a, viewers := ownerMarksFixture(t)
	ctx := t.Context()
	seen := func(app string, viewer *core.User) string {
		t.Helper()
		rows, err := surfaceLiveTV{app: a, surface: app}.Channels(ctx, viewer)
		if err != nil {
			t.Fatal(err)
		}
		var on []string
		for _, row := range rows {
			if row.Favorite {
				on = append(on, row.ID)
			}
			guid, _ := ids.StringGUID(ids.Channel, row.ID)
			one, err := (surfaceLiveTV{app: a, surface: app}).ResolveChannelGUID(ctx, viewer, guid)
			if err != nil || one.Favorite != row.Favorite {
				t.Errorf("%s alone in %s: %t, %v", row.ID, app, one.Favorite, err)
			}
		}
		return strings.Join(on, " ")
	}
	want := func(who string, viewer *core.User, favourites string) {
		t.Helper()
		for _, app := range []string{"jellyfin", "emby", "vela"} {
			if got := seen(app, viewer); got != favourites {
				t.Errorf("%s in %s has %q, want %q", who, app, got, favourites)
			}
		}
		own, err := a.livetv.ChannelFavorites(ctx, viewer)
		if got := strings.Join(slices.Sorted(maps.Keys(own)), " "); err != nil || got != favourites {
			t.Errorf("%s has %q, want %q, %v", who, got, favourites, err)
		}
	}
	star := func(app string, viewer *core.User, id string, on bool) {
		t.Helper()
		if err := (surfaceLiveTV{app: a, surface: app}).SetChannelFavorite(ctx, viewer, id, on); err != nil {
			t.Fatal(err)
		}
	}
	mark := func(id string, on bool) {
		t.Helper()
		c, err := a.livetv.Channel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c.Favorite = on
		if _, err := a.livetv.SaveChannel(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	owner, stars, unstars, none := viewers[0], viewers[1], viewers[2], viewers[3]
	for i, viewer := range viewers {
		want(fmt.Sprint("viewer ", i), viewer, "c1 c2")
	}
	star("vela", stars, "c3", true)
	want("who starred one more", stars, "c1 c2 c3")
	star("jellyfin", unstars, "c1", false)
	want("who took one away", unstars, "c2")
	star("jellyfin", unstars, "c2", false)
	want("who took the last away", unstars, "")
	want("who never touched one", none, "c1 c2")
	mark("c3", true)
	mark("c1", false)
	want("who never touched one, after the owner's change", none, "c2 c3")
	want("the owner", owner, "c2 c3")
	want("who has a list of their own", stars, "c1 c2 c3")
	want("who has an empty one", unstars, "")

	// Stars at Plex are no change of the list here: they stand beside the owner's marks,
	// come and go, and the first change here takes over both.
	atPlex := viewers[4]
	plex := func(ids ...string) {
		t.Helper()
		if err := (surfaceLiveTV{app: a, surface: "plex"}).SyncChannelFavorites(ctx, atPlex, ids); err != nil {
			t.Fatal(err)
		}
	}
	plex()
	want("who has no star at Plex", atPlex, "c2 c3")
	plex("c4")
	want("who has one at Plex", atPlex, "c2 c3 c4")
	plex()
	want("who has none there any more", atPlex, "c2 c3")
	plex("c3", "c4")
	want("who has a mark there, too", atPlex, "c2 c3 c4")
	star("vela", atPlex, "c2", false)
	want("who took a mark away beside stars at Plex", atPlex, "c3 c4")
	plex("c4")
	want("who then took one away at Plex", atPlex, "c4")
	plex()
	want("who has none left", atPlex, "")
	// As version 0.4.2 has left it: only the star from Plex, and the date.
	if _, err := a.db.ExecContext(ctx, `DELETE FROM favorites_kind_revisions WHERE viewer_id=? AND kind='channel-own'`, atPlex.ID); err != nil {
		t.Fatal(err)
	}
	plex("c1")
	if _, err := a.db.ExecContext(ctx, `DELETE FROM favorites_kind_revisions WHERE viewer_id=? AND kind='channel-own'`, atPlex.ID); err != nil {
		t.Fatal(err)
	}
	want("who opened Plex once in 0.4.2", atPlex, "c1 c2 c3")

	// A channel that one app doesn't show is still in the list that is made there.
	c, err := a.livetv.Channel(ctx, "c3")
	if err != nil {
		t.Fatal(err)
	}
	c.HiddenApps = []string{"jellyfin"}
	if _, err := a.livetv.SaveChannel(ctx, c); err != nil {
		t.Fatal(err)
	}
	star("jellyfin", none, "c1", true)
	if got := seen("vela", none); got != "c1 c2 c3" {
		t.Errorf("in Vela, after a star in Jellyfin: %q", got)
	}
}

func ownerMarksFixture(t *testing.T) (*App, []*core.User) {
	t.Helper()
	a := setupTestAppOwnerWith(t, Options{})
	ctx := t.Context()
	for i := range 4 {
		id := fmt.Sprint("c", i+1)
		if _, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: id, Number: fmt.Sprint(i + 1), Name: "Channel " + id, Kind: "iptv", StreamURL: "http://iptv.invalid/" + id, Enabled: true, Favorite: i < 2}); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	viewers := []*core.User{owner}
	for i := range 4 {
		id, err := local.CreateViewer(ctx, fmt.Sprint("viewer", i), "password-1234")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.users.RefreshViewers(ctx); err != nil {
			t.Fatal(err)
		}
		viewer, err := a.users.ActiveUser(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		viewers = append(viewers, viewer)
	}
	return a, viewers
}

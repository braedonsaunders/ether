package app

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/safety"
)

func TestFirstVersionMenu(t *testing.T) {
	ctx := t.Context()
	media := &pageMedia{operabilityMedia: &operabilityMedia{tmdb: pageFilm.IDs.TMDB, relID: "A", body: make([]byte, 8<<20)}}
	media.both.Store(true)
	dir := t.TempDir()
	a, owner, _ := openPageApp(t, dir, media, "jellyfin")
	if err := a.cfg.Update(func(c *config.Config) error {
		c.Resolver.OfferHigherVersions = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	found, err := a.resolver.SearchReleases(ctx, &pageFilm, resolver.SearchOptions{Fresh: true})
	if err != nil || len(found.Releases) != 2 {
		t.Fatalf("seed search = %v, %v", found, err)
	}

	item := "/Items/" + ids.RatingKeyGUID(pageFilm.Key)
	read := func(c mountedClient, path string, want int) string {
		t.Helper()
		var doc struct{ MediaSources []struct{ ID, Name string } }
		if err := json.Unmarshal([]byte(c.call(http.MethodGet, item+path, "")), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.MediaSources) != want {
			t.Errorf("%s: got %v, want %d sources", path, doc.MediaSources, want)
			return ""
		}
		if want > 1 {
			pick := doc.MediaSources[1].ID
			if pick == "" || pick == doc.MediaSources[0].ID || pick == "A" || pick == "B" {
				t.Errorf("%s: missing scoped handle: %v", path, doc.MediaSources)
			}
			return pick
		}
		return ""
	}

	// Infuse keeps this first page. No prior menu read or Play on this device.
	c := newMountedClient(ctx, t, a, owner, "jellyfin", "Infuse-Direct")
	first := read(c, "?Fields=MediaSources,MediaStreams", 2)
	second := read(c, "/PlaybackInfo?IsPlayback=false", 2)
	if first != second {
		t.Errorf("detail and PlaybackInfo offered different copies: %q, %q", first, second)
	}

	// Expire the menu while retaining the title's search.
	a.resolver.InvalidateDetailVariants()
	if again := read(c, "?Fields=MediaSources,MediaStreams", 2); again != first {
		t.Errorf("reopened menu changed the pick from %q to %q", first, again)
	}
	a.resolver.InvalidateDetailVariants()
	if again := read(c, "/PlaybackInfo?IsPlayback=false", 2); again != first {
		t.Errorf("cold PlaybackInfo changed the pick from %q to %q", first, again)
	}

	if first != "" {
		play := c.playCopy(a, owner, "jellyfin", first)
		if got := play.Resolution.Release.ID; got != "A" {
			t.Errorf("alternate opened %q, want A", got)
		}
		a.playback.Stop(play.ID)
		read(c, "?Fields=MediaSources,MediaStreams", 2)
	}

	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	id, err := local.CreateViewer(ctx, "limited", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.safety.Put(ctx, id, safety.Policy{RemoteDisabled: true}); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.ActiveUser(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	limited := newMountedClient(ctx, t, a, viewer, "jellyfin", "Infuse-Direct")
	read(limited, "?Fields=MediaSources,MediaStreams", 1)

	// After a restart no search can supply either release. The first two
	// answers must still name the same alternate from the stored set.
	a.Close()
	offline := &pageMedia{operabilityMedia: &operabilityMedia{}}
	a, owner, _ = openPageApp(t, dir, offline, "jellyfin")
	c = newMountedClient(ctx, t, a, owner, "jellyfin", "Infuse-Direct")
	reopened := read(c, "?Fields=MediaSources,MediaStreams", 2)
	if preview := read(c, "/PlaybackInfo?IsPlayback=false", 2); preview != reopened || reopened != first {
		t.Errorf("alternate before restart %q, after restart %q and %q", first, reopened, preview)
	}
}

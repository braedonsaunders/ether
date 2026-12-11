package plex

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

func TestWatchlistDetailAndArtworkRemainReachableWhenAvailabilityGateClosed(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	ctx := context.Background()
	db := discoveryDB(t)

	wildwood := core.Title{
		Key:           core.MovieKey(791523),
		Type:          core.TypeMovie,
		Title:         "Wildwood",
		Year:          2026,
		Released:      fixedNow.Add(-10 * 24 * time.Hour),
		ContentRating: "PG-13",
		PosterPath:    "/wildwood.jpg",
		BackdropPath:  "/wildwood-bg.jpg",
	}
	upcoming := core.Title{
		Key:           core.MovieKey(1003596),
		Type:          core.TypeMovie,
		Title:         "Future Watchlist Film",
		Year:          2026,
		Released:      fixedNow.Add(30 * 24 * time.Hour),
		ContentRating: "PG-13",
		PosterPath:    "/future-wl.jpg",
	}
	f.catalog.titles[wildwood.Key] = wildwood
	f.catalog.titles[upcoming.Key] = upcoming

	wl := watchlist.New(db, watchlist.Options{Catalog: f.catalog})
	if err := wl.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	if err := wl.Remind(ctx, owner, wildwood.Key); err != nil {
		t.Fatal(err)
	}
	if err := wl.Remind(ctx, owner, upcoming.Key); err != nil {
		t.Fatal(err)
	}
	f.srv.setDiscovery((&discovery.Features{Watchlist: wl, Overlays: overlays.New(db, overlays.Options{})}).Frontend())

	// Simulate availability_gate hiding both titles.
	f.srv.setFilterAvailable(func(_ context.Context, titles []core.Title) []core.Title {
		var out []core.Title
		for _, title := range titles {
			if title.Key != wildwood.Key && title.Key != upcoming.Key {
				out = append(out, title)
			}
		}
		return out
	})

	// Owner has Wildwood on Watchlist: detail page, batch metadata, and thumb must succeed.
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String()); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Wildwood"`) {
		t.Fatalf("owner watchlisted detail = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String()+","+fightClub.Key.String()); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Wildwood"`) {
		t.Fatalf("owner watchlisted batch = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String()+"/thumb/1"); rec.Code != http.StatusOK {
		t.Fatalf("owner watchlisted thumb = %d", rec.Code)
	}

	// Owner's future watchlisted movie returns placeholder metadata + thumb rather than 404.
	if rec := f.get(t, "/library/metadata/"+upcoming.Key.String()); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Future Watchlist Film"`) {
		t.Fatalf("owner future watchlisted detail = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+upcoming.Key.String()+"/thumb/1"); rec.Code != http.StatusOK {
		t.Fatalf("owner future watchlisted thumb = %d", rec.Code)
	}

	// Friend does NOT have Wildwood on their Watchlist: stays hidden (404).
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String(), "X-Plex-Token", friendToken); rec.Code != http.StatusNotFound {
		t.Fatalf("non-watchlisted friend detail = %d, want 404", rec.Code)
	}
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String()+"/thumb/1", "X-Plex-Token", friendToken); rec.Code != http.StatusNotFound {
		t.Fatalf("non-watchlisted friend thumb = %d, want 404", rec.Code)
	}

	// Restricted viewer whose content rating forbids PG-13 stays blocked even if watchlisted.
	kid := core.User{ID: 30, Username: "kid", MaxContentRating: "G"}
	f.srv.testAuth().users["kid"] = kid
	if _, err := db.ExecContext(ctx, `INSERT INTO watchlist_items(user_id,item_key,source,title,added) VALUES(30,?,'manual','{}',1)`, int64(wildwood.Key)); err != nil {
		t.Fatal(err)
	}
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String(), "X-Plex-Token", "kid"); rec.Code != http.StatusNotFound {
		t.Fatalf("restricted kid detail = %d, want 404", rec.Code)
	}
	if rec := f.get(t, "/library/metadata/"+wildwood.Key.String()+"/thumb/1", "X-Plex-Token", "kid"); rec.Code != http.StatusNotFound {
		t.Fatalf("restricted kid thumb = %d, want 404", rec.Code)
	}
}

func TestWatchlistTVChildrenAllLeavesAndPlayQueueWhenAvailabilityGateClosed(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	ctx := context.Background()
	db := discoveryDB(t)

	showKey := core.ShowKey(88001)
	seasonKey := core.SeasonKey(88001, 1)
	epKey := core.EpisodeKey(88001, 1, 1)
	show := core.Title{
		Key:           showKey,
		Type:          core.TypeShow,
		Title:         "Gated Watchlist Show",
		Year:          2026,
		Released:      fixedNow.Add(-20 * 24 * time.Hour),
		ContentRating: "TV-14",
		PosterPath:    "/show.jpg",
	}
	season := core.Title{
		Key:        seasonKey,
		Type:       core.TypeSeason,
		Title:      "Season 1",
		ShowKey:    showKey,
		ShowTitle:  show.Title,
		Season:     1,
		Released:   fixedNow.Add(-20 * 24 * time.Hour),
		PosterPath: "/season.jpg",
	}
	ep := core.Title{
		Key:       epKey,
		Type:      core.TypeEpisode,
		Title:     "Pilot",
		ShowKey:   showKey,
		ShowTitle: show.Title,
		Season:    1,
		Episode:   1,
		Released:  fixedNow.Add(-20 * 24 * time.Hour),
		StillPath: "/ep1.jpg",
	}
	f.catalog.titles[show.Key] = show
	f.catalog.titles[season.Key] = season
	f.catalog.titles[ep.Key] = ep
	f.catalog.children[show.Key] = []core.RatingKey{season.Key}
	f.catalog.children[season.Key] = []core.RatingKey{ep.Key}

	wl := watchlist.New(db, watchlist.Options{Catalog: f.catalog})
	if err := wl.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	if err := wl.Remind(ctx, owner, show.Key); err != nil {
		t.Fatal(err)
	}
	f.srv.setDiscovery((&discovery.Features{Watchlist: wl, Overlays: overlays.New(db, overlays.Options{})}).Frontend())

	// Hide show, season, and episode behind availability_gate.
	f.srv.setFilterAvailable(func(_ context.Context, titles []core.Title) []core.Title {
		var out []core.Title
		for _, title := range titles {
			if title.Key != show.Key && title.Key != season.Key && title.Key != ep.Key {
				out = append(out, title)
			}
		}
		return out
	})

	// Watchlisted TV show: seasons (/children), episodes (/children), /allLeaves, /parent, /grandparent, and PlayQueue must all work.
	if rec := f.get(t, "/library/metadata/"+show.Key.String()+"/children"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Season 1"`) {
		t.Fatalf("watchlisted show /children = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+season.Key.String()+"/children"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Pilot"`) {
		t.Fatalf("watchlisted season /children = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+show.Key.String()+"/allLeaves"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Pilot"`) {
		t.Fatalf("watchlisted show /allLeaves = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+ep.Key.String()+"/parent"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Season 1"`) {
		t.Fatalf("watchlisted episode /parent = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.get(t, "/library/metadata/"+ep.Key.String()+"/grandparent"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `title="Gated Watchlist Show"`) {
		t.Fatalf("watchlisted episode /grandparent = %d %s", rec.Code, rec.Body.String())
	}
	pq := f.request(t, http.MethodPost, "/playQueues?type=video&uri=server://"+f.srv.identity().MachineIdentifier+"/com.plexapp.plugins.library/library/metadata/"+ep.Key.String()+"&continuous=1", nil)
	if pq.Code != http.StatusOK || !strings.Contains(pq.Body.String(), `title="Pilot"`) {
		t.Fatalf("watchlisted episode POST /playQueues = %d %s", pq.Code, pq.Body.String())
	}

	// Non-watchlisted friend stays blocked (404).
	if rec := f.get(t, "/library/metadata/"+show.Key.String()+"/children", "X-Plex-Token", friendToken); rec.Code != http.StatusNotFound {
		t.Fatalf("non-watchlisted friend show /children = %d, want 404", rec.Code)
	}
}

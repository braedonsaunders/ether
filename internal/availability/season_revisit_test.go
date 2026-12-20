package availability

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
)

// A viewer opens a season before its next episode airs. The episode airs and
// is posted, but no release feed lists it (its page allowance ran out). The
// background pass must search the season again so the episode is not left
// hidden until someone happens to open the show.
func TestRevisitSeasonFindsAiredHiddenEpisode(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

	cfg := config.Defaults(t.TempDir())
	cfg.Availability.Monitor = false
	cfg.Availability.Verify = false
	cfg.Availability.Debrid = false
	cfg.Availability.ShowMode = config.ModePlayable
	cfg.Usenet.Providers = []config.UsenetProvider{{Enabled: true, Host: "fake"}}

	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	res := resolver.New(nil, nil, nil, cfg, resolver.Options{})
	defer res.Close()

	const tmdb = 500
	showKey := core.ShowKey(tmdb)
	seasonKey := core.SeasonKey(tmdb, 1)
	for _, title := range []core.Title{
		{Key: showKey, Type: core.TypeShow, IDs: core.IDs{TMDB: tmdb}, Title: "Small Town Test", Year: 2026, Language: "en", Released: now.Add(-14 * 24 * time.Hour)},
		{Key: seasonKey, Type: core.TypeSeason, ShowKey: showKey, ShowTitle: "Small Town Test", Season: 1, Title: "Season 1", Year: 2026, Language: "en", Released: now.Add(-14 * 24 * time.Hour)},
	} {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	episode := func(n int, released time.Time) core.Title {
		return core.Title{
			Key: core.EpisodeKey(tmdb, 1, n), Type: core.TypeEpisode, ShowKey: showKey, ShowTitle: "Small Town Test",
			ShowYear: 2026, Season: 1, Episode: n, Title: "Episode", Year: 2026, Language: "en", Released: released,
		}
	}
	e2 := episode(2, now.Add(24*time.Hour))
	for _, ep := range []core.Title{episode(1, now.Add(-7*24*time.Hour)), e2, episode(3, now.Add(8*24*time.Hour))} {
		if err := cat.UpsertTitle(ctx, ep, true); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu       sync.Mutex
		searches int
		posted   bool
	)
	search := func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
		mu.Lock()
		defer mu.Unlock()
		searches++
		if !posted || req.Title != "Small Town Test" {
			return nil, nil
		}
		return []core.Release{{ID: "stt-e02", Name: "Small.Town.Test.S01E02.1080p.WEB-DL.x264", Protocol: core.ProtocolUsenet, Indexer: "NZB", Size: 2 << 30}}, nil
	}
	val := selectiveValidator{r: res, verify: func(ep core.Title, r core.Release) error {
		if ep.Key == e2.Key && r.ID == "stt-e02" {
			return nil
		}
		return core.ErrArticleMissing
	}}
	newSvc := func() *Service {
		t.Helper()
		s, err := New(Deps{
			DB: db, Config: func() config.Config { return cfg }, Feeds: tvFeed(), Catalog: cat,
			Validator: val, Search: search, Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	gateOpen := func() bool {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM availability_gate WHERE rating_key=? AND closed=0`, int64(e2.Key)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}
	searchCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return searches
	}

	// The viewer opens the season the day before E02 airs: nothing is posted.
	svc := newSvc()
	svc.RevealSeason(ctx, seasonKey)
	svc.bg.Wait()
	svc.Close()
	if searchCount() == 0 {
		t.Fatal("opening the season did not search it")
	}
	if gateOpen() {
		t.Fatal("E02 was revealed before any release existed")
	}

	// A day and a half after E02 aired it has been posted, but nobody opens
	// the show again. The background pass searches the season once more.
	now = now.Add(60 * time.Hour)
	mu.Lock()
	posted = true
	mu.Unlock()
	before := searchCount()
	svc = newSvc()
	svc.revisitSeasons(ctx, cfg.Availability)
	svc.bg.Wait()
	if searchCount() == before {
		t.Fatal("background pass did not search the season with an aired hidden episode")
	}
	if !gateOpen() {
		t.Fatal("aired episode with a verified release is still hidden")
	}

	// The episode is now playable: a later pass has nothing to look for.
	now = now.Add(seasonRevealCooldown + time.Minute)
	before = searchCount()
	svc.revisitSeasons(ctx, cfg.Availability)
	svc.bg.Wait()
	svc.Close()
	if searchCount() != before {
		t.Fatalf("background pass searched a season with nothing hidden: %d searches", searchCount()-before)
	}
}

// An episode that aired long ago and never appeared is not searched forever.
func TestRevisitSeasonStopsAfterWindow(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.ShowMode = config.ModePlayable
	cat, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	const tmdb = 501
	showKey, seasonKey := core.ShowKey(tmdb), core.SeasonKey(tmdb, 1)
	for _, title := range []core.Title{
		{Key: showKey, Type: core.TypeShow, IDs: core.IDs{TMDB: tmdb}, Title: "Stale Show", Year: 2026, Language: "en", Released: now.Add(-20 * 24 * time.Hour)},
		{Key: seasonKey, Type: core.TypeSeason, ShowKey: showKey, Season: 1, Title: "Season 1", Year: 2026, Released: now.Add(-20 * 24 * time.Hour)},
		{Key: core.EpisodeKey(tmdb, 1, 1), Type: core.TypeEpisode, ShowKey: showKey, ShowTitle: "Stale Show", Season: 1, Episode: 1, Title: "One", Year: 2026, Released: now.Add(-20 * 24 * time.Hour)},
		{Key: core.EpisodeKey(tmdb, 1, 2), Type: core.TypeEpisode, ShowKey: showKey, ShowTitle: "Stale Show", Season: 1, Episode: 2, Title: "Two", Year: 2026, Released: now.Add(24 * time.Hour)},
	} {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	var searches int
	svc, err := New(Deps{
		DB: db, Config: func() config.Config { return cfg }, Feeds: tvFeed(), Catalog: cat,
		Validator: selectiveValidator{},
		Search:    func(context.Context, core.SearchRequest) ([]core.Release, error) { searches++; return nil, nil },
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO availability_season_reveal(season_key,checked_at) VALUES(?,?)`, int64(seasonKey), now.Unix()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24*time.Hour + seasonRevisitWindow + time.Hour)
	svc.revisitSeasons(ctx, cfg.Availability)
	svc.bg.Wait()
	if searches != 0 {
		t.Fatalf("searched for an episode %v past its air date", seasonRevisitWindow)
	}
}

// tvFeed is a release feed covering TV, so episodes use the playable gate
// rather than their air date.
func tvFeed() *fakeFeeds {
	return &fakeFeeds{sources: []core.ReleaseFeed{{ID: "feed", Name: "NZB", Generation: "one", Protocol: core.ProtocolUsenet, Supported: true}}}
}

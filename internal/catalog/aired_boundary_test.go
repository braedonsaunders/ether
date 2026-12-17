package catalog

import (
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteAiredCacheStopsAtPremiereAndNextEpisode(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) == store.Postgres {
		t.Skip("SQLite season projections")
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c, err := New(db, nil, config.Catalog{}, slog.Default(), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	show := core.ShowKey(101)
	for _, title := range []core.Title{
		{Key: show, Type: core.TypeShow, Title: "Show", Released: now.Add(-time.Hour)},
		{Key: core.SeasonKey(101, 1), Type: core.TypeSeason, ShowKey: show, Season: 1, Released: now.Add(20 * time.Second)},
		{Key: core.EpisodeKey(101, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Released: now.Add(-time.Hour)},
		{Key: core.EpisodeKey(101, 1, 2), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 2, Released: now.Add(40 * time.Second)},
	} {
		if err := c.UpsertTitle(ctx, title, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		seconds, episodes int
		hit               bool
	}{
		{0, 0, false}, {19, 0, true}, {20, 1, false}, {39, 1, true}, {40, 2, false}, {41, 2, true}, {19, 0, false},
	} {
		qctx, stats := store.WithQueryStats(ctx)
		got, err := c.loadAiredCounts(qctx, now.Add(time.Duration(tc.seconds)*time.Second), []core.RatingKey{show}, c.WriteGeneration())
		if err != nil {
			t.Fatal(err)
		}
		if n := got.shows[show].episodes; n != tc.episodes || (stats.Queries() == 0) != tc.hit {
			t.Fatalf("at +%ds got %d episodes and %d queries, want %d episodes and cache hit %t", tc.seconds, n, stats.Queries(), tc.episodes, tc.hit)
		}
	}
}

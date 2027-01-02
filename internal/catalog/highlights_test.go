package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type rankChartClient struct{ chartClient }

func (c *rankChartClient) TrendingTV(context.Context, string, int) (*tmdb.Paged[tmdb.TVShow], error) {
	c.calls.Add(1)
	return nil, errors.New("offline")
}

func TestHighlightsComeFromWhatIsStored(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	client := &rankChartClient{}
	client.fail.Store(true)
	c, err := New(db, client, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	film, show := core.MovieKey(7), core.ShowKey(8)
	titles := []core.Title{
		{Key: film, Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 7}},
		{Key: show, Type: core.TypeShow, Title: "Show", IDs: core.IDs{TMDB: 8}},
	}
	if err := c.upsertSummaries(ctx, titles, true); err != nil {
		t.Fatal(err)
	}
	for _, cr := range []struct {
		key        core.RatingKey
		person     int
		name       string
		role, kind string
		ord        int
	}{
		{film, 1, "Second Director", "Director", "director", 1},
		{film, 2, "First Director", "Director", "director", 0},
		{film, 3, "A Writer", "Creator", "crew", 0},
		{show, 4, "A Producer", "Producer", "crew", 0},
		{show, 5, "The Creator", "Creator", "crew", 1},
		{film, 6, "The Lead", "Lead", "cast", 0},
		{film, 7, "Second Billed", "Friend", "cast", 1},
		{show, 8, "Second Billed", "Friend", "cast", 1},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_credits(key,person_tmdb,name,role,kind,ord) VALUES(?,?,?,?,?,?)`, int64(cr.key), cr.person, cr.name, cr.role, cr.kind, cr.ord); err != nil {
			t.Fatal(err)
		}
	}
	makers, err := c.LeadMakers(ctx, []core.RatingKey{film, show, core.MovieKey(9)})
	if err != nil || len(makers) != 2 || makers[film] != "First Director" || makers[show] != "The Creator" {
		t.Fatalf("makers = %v, %v", makers, err)
	}
	cast, err := c.FirstBilled(ctx, []core.RatingKey{film, show})
	if err != nil || cast[film] != "The Lead" || cast[show] != "" {
		t.Fatalf("first billed = %v, %v", cast, err)
	}

	chart := func(typ string, at time.Time, items ...core.Title) {
		raw, _ := json.Marshal(items)
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_trends(name,media_type,items,fetched_at) VALUES('trending_day',?,?,?)`, typ, string(raw), at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	chart("movie", now.Add(-time.Hour), core.Title{Key: core.MovieKey(1)}, titles[0])
	chart("show", now.Add(-72*time.Hour), titles[1])
	ranks := c.TrendRanks(ctx)
	if ranks[film] != 2 || ranks[show] != 0 {
		t.Fatalf("ranks = %v: the film is second today, the shows' chart is three days old", ranks)
	}
}

func TestTrendRanksKeepTheLastChartOnReadFailure(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	client := &rankChartClient{}
	client.fail.Store(true)
	c, err := New(db, client, config.Catalog{}, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer c.waitHydrations()
	film, show := core.MovieKey(7), core.ShowKey(8)
	writeChart := func(typ core.MediaType, at time.Time, items string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO catalog_trends(name,media_type,items,fetched_at) VALUES('trending_day',?,?,?)
ON CONFLICT(name,media_type) DO UPDATE SET items=excluded.items,fetched_at=excluded.fetched_at`, typ, items, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	filmChart, _ := json.Marshal([]core.Title{{Key: film}})
	showChart, _ := json.Marshal([]core.Title{{Key: show}})
	writeChart(core.TypeMovie, now, string(filmChart))
	writeChart(core.TypeShow, now, string(showChart))
	want := map[core.RatingKey]int{film: 1, show: 1}
	assertRanks := func(ctx context.Context, want map[core.RatingKey]int) {
		t.Helper()
		if got := c.TrendRanks(ctx); !maps.Equal(got, want) {
			t.Errorf("ranks = %v, want %v", got, want)
		}
		c.waitHydrations()
		if n := client.calls.Load(); n != 0 {
			t.Errorf("provider was called %d times", n)
		}
	}
	assertRanks(ctx, want)
	now = now.Add(trendRankMemo)
	left, cancel := context.WithCancel(ctx)
	cancel()
	assertRanks(left, want)
	now = now.Add(trendRankMemo)
	// The movie would normally refresh. A failure reading the second chart
	// must leave both ranks alone and must not refresh either chart.
	writeChart(core.TypeMovie, now.Add(-48*time.Hour), string(filmChart))
	writeChart(core.TypeShow, now, "invalid chart")
	assertRanks(ctx, want)
	writeChart(core.TypeMovie, now, `[]`)
	writeChart(core.TypeShow, now, string(showChart))
	assertRanks(ctx, want)
	now = now.Add(trendRankRetry)
	assertRanks(ctx, map[core.RatingKey]int{show: 1})
}

package catalog

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// seedNamesakeTitle writes a released movie/show row the Namesakes lookup reads.
func seedNamesakeTitle(t *testing.T, c *Catalog, key core.RatingKey, typ core.MediaType, title string, year int) {
	t.Helper()
	released := time.Date(year, 3, 1, 0, 0, 0, 0, time.UTC)
	err := c.upsert(context.Background(), core.Title{
		Key: key, Type: typ, Title: title, Year: year, Released: released, Runtime: 90 * time.Minute,
	}, upsertOpts{})
	if err != nil {
		t.Fatal(err)
	}
}

// TestNamesakesArticleAndYearWindow is the catalogue-side invariant: a
// namesake is a same-type title whose normalized name matches ("The Runner"
// vs "Runner") and whose year is within one; a year gap or a different
// normalized name is not.
func TestNamesakesArticleAndYearWindow(t *testing.T) {
	ctx := context.Background()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler),
		WithNow(func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }))
	if err != nil {
		t.Fatal(err)
	}
	seedNamesakeTitle(t, c, core.MovieKey(1), core.TypeMovie, "Runner", 2026)
	seedNamesakeTitle(t, c, core.MovieKey(2), core.TypeMovie, "The Runner", 2026) // article-only
	seedNamesakeTitle(t, c, core.MovieKey(3), core.TypeMovie, "Runner", 1998)     // year gap
	seedNamesakeTitle(t, c, core.ShowKey(4), core.TypeShow, "Runner", 2026)       // other type
	seedNamesakeTitle(t, c, core.MovieKey(5), core.TypeMovie, "Runner 2", 2026)   // different normalized title

	for _, tc := range []struct {
		key  core.RatingKey
		want bool
	}{
		{core.MovieKey(1), true},  // "The Runner" 2026 namesakes it
		{core.MovieKey(2), true},  // "Runner" 2026 namesakes it
		{core.MovieKey(3), false}, // year gap beyond +-1
		{core.ShowKey(4), false},  // a show is not a movie namesake
		{core.MovieKey(5), false}, // "Runner 2" is a different title
	} {
		got, err := c.Namesakes(ctx, tc.key)
		if err != nil {
			t.Fatalf("key %d: %v", tc.key, err)
		}
		if got != tc.want {
			t.Errorf("key %d: namesake = %v, want %v", tc.key, got, tc.want)
		}
	}
}

func TestSeriesNamesakeUsesDifferentYearAndSameType(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	seedNamesakeTitle(t, c, core.ShowKey(1), core.TypeShow, "Runner", 1984)
	seedNamesakeTitle(t, c, core.ShowKey(2), core.TypeShow, "The Runner", 2024)
	seedNamesakeTitle(t, c, core.ShowKey(3), core.TypeShow, "Firefly", 2002)
	seedNamesakeTitle(t, c, core.MovieKey(4), core.TypeMovie, "Firefly", 2024)
	for _, tc := range []struct {
		key   core.RatingKey
		title string
		year  int
		want  bool
	}{
		{core.ShowKey(1), "Runner", 1984, true},
		{core.ShowKey(2), "The Runner", 2024, true},
		{core.ShowKey(3), "Firefly", 2002, false},
	} {
		got, err := c.SeriesNamesake(context.Background(), tc.key, tc.title, tc.year)
		if err != nil || got != tc.want {
			t.Fatalf("%s: got %v, %v; want %v", tc.title, got, err, tc.want)
		}
	}
}

func TestUpdateRuntimePersistsAndInvalidatesCache(t *testing.T) {
	ctx := context.Background()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler),
		WithNow(func() time.Time { return time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) }))
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(42)
	seedNamesakeTitle(t, c, key, core.TypeMovie, "The Runner", 2026)

	// Populate titleCache before updating runtime.
	got, err := c.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Runtime != 90*time.Minute {
		t.Fatalf("initial runtime = %v, want 90m", got.Runtime)
	}

	want := 97*time.Minute + 56*time.Second
	if err := c.UpdateRuntime(ctx, key, want); err != nil {
		t.Fatal(err)
	}
	got, err = c.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if got.Runtime != want {
		t.Fatalf("updated runtime = %v, want %v", got.Runtime, want)
	}
}

// TestEpisodeNamesakeRuntimes lists the same-numbered episode's runtime in
// other shows of the same name, and nothing for a different name or an
// episode number the other show doesn't have.
func TestEpisodeNamesakeRuntimes(t *testing.T) {
	ctx := context.Background()
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	seedNamesakeTitle(t, c, core.ShowKey(60862), core.TypeShow, "JoJo's Bizarre Adventure", 1993)
	seedNamesakeTitle(t, c, core.ShowKey(45790), core.TypeShow, "JoJo's Bizarre Adventure", 2012)
	seedNamesakeTitle(t, c, core.ShowKey(99), core.TypeShow, "JoJo's Bizarre Adventure: Golden Wind", 2018)
	episode := func(show int64, s, e int, runtime time.Duration) core.RatingKey {
		t.Helper()
		key := core.EpisodeKey(show, s, e)
		err := c.upsert(ctx, core.Title{Key: key, Type: core.TypeEpisode, ShowKey: core.ShowKey(show), Season: s, Episode: e,
			Runtime: runtime, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}, upsertOpts{})
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	ova1 := episode(60862, 1, 1, 35*time.Minute)
	ova5 := episode(60862, 1, 5, 30*time.Minute)
	series1 := episode(45790, 1, 1, 24*time.Minute)
	episode(99, 1, 1, 23*time.Minute)

	for _, tc := range []struct {
		key  core.RatingKey
		want []time.Duration
	}{
		{ova1, []time.Duration{24 * time.Minute}},
		{series1, []time.Duration{35 * time.Minute}},
		{ova5, nil},
	} {
		got, err := c.EpisodeNamesakeRuntimes(ctx, tc.key)
		if err != nil {
			t.Fatalf("key %d: %v", tc.key, err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("key %d: runtimes = %v, want %v", tc.key, got, tc.want)
		}
	}
}

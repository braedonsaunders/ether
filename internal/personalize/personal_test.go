package personalize

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"slices"
	"testing"
)

func TestPersonalPicksRespectViewerSafety(t *testing.T) {
	titles := []core.Title{
		{Key: core.MovieKey(901), Type: core.TypeMovie, Title: "Safe", ContentRating: "G", Genres: []string{"Comedy"}},
		{Key: core.MovieKey(902), Type: core.TypeMovie, Title: "Above cap", ContentRating: "R"},
		{Key: core.MovieKey(903), Type: core.TypeMovie, Title: "Blocked genre", ContentRating: "G", Genres: []string{"Horror"}},
		{Key: core.MovieKey(904), Type: core.TypeMovie, Title: "Not interested", ContentRating: "G"},
	}
	h := newHarness(t, func(o *Options) {
		o.PersonalWatchlist = func(context.Context, *core.User) ([]core.Title, error) { return titles, nil }
		o.NotInterested = func(context.Context, *core.User) ([]NotInterestedSignal, error) {
			return []NotInterestedSignal{{Key: titles[3].Key}}, nil
		}
		o.Allowed = func(_ context.Context, _ *core.User, t *core.Title) bool {
			for _, g := range t.Genres {
				if g == "Horror" {
					return false
				}
			}
			return true
		}
	})
	u := &core.User{ID: 42, MaxContentRating: "PG"}
	picks, err := h.e.Picks(context.Background(), u, map[string]float64{"watchlist": 100}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) != 1 || picks[0].Title.Key != titles[0].Key {
		t.Fatalf("unsafe picks: %#v", picks)
	}
	for _, p := range picks {
		if !contentrating.Allowed(p.Title.ContentRating, u.MaxContentRating) {
			t.Fatal("rating leak")
		}
		for _, g := range p.Title.Genres {
			if g == "Horror" {
				t.Fatal("genre leak")
			}
		}
	}
}

func TestPersonalPicksSkipHiddenHomeRows(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	u := core.User{ID: 42}
	h.rebuild(u)
	p := rpage(core.PageHome)

	mustSavePage(t, h.e, p)
	picks, err := h.e.Picks(ctx, &u, map[string]float64{"picked": 100}, 24)
	if err != nil || len(picks) != 0 {
		t.Fatalf("picks from hidden rows: %+v, %v", picks, err)
	}
}

// A series that its provider has deleted is left out. It doesn't cost the viewer the
// whole channel.
func TestPersonalPicksLeaveOutAMissingSeries(t *testing.T) {
	gone, film := core.ShowKey(990001), core.MovieKey(990002)
	h := newHarness(t, func(o *Options) {
		o.PersonalWatchlist = func(context.Context, *core.User) ([]core.Title, error) {
			return []core.Title{{Key: gone, Type: core.TypeShow, Title: "Gone"}, {Key: film, Type: core.TypeMovie, Title: "Film"}}, nil
		}
		o.Catalog = goneSeries{o.Catalog, gone}
	})
	picks, err := h.e.Picks(context.Background(), &core.User{ID: 42}, map[string]float64{"watchlist": 100}, 10)
	if err != nil || len(picks) != 1 || picks[0].Title.Key != film {
		t.Fatalf("picks beside a missing series: %+v, %v", picks, err)
	}
}

type goneSeries struct {
	core.Catalog
	key core.RatingKey
}

func (c goneSeries) Children(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	if key == c.key {
		return nil, core.ErrNotFound
	}
	return c.Catalog.Children(ctx, key)
}

// While the provider doesn't answer there is no plan, rather than one of films alone that
// would air for two days. One silent series among many doesn't matter.
func TestPersonalPicksWaitForASilentProvider(t *testing.T) {
	const series = 12
	silent := map[core.RatingKey]bool{}
	h := newHarness(t, func(o *Options) {
		o.PersonalWatchlist = func(context.Context, *core.User) ([]core.Title, error) {
			titles := []core.Title{{Key: core.MovieKey(990100), Type: core.TypeMovie, Title: "Film"}}
			for i := range series {
				titles = append(titles, core.Title{Key: core.ShowKey(int64(990200 + i)), Type: core.TypeShow, Title: "Series"})
			}
			return titles, nil
		}
		o.Catalog = silentSeries{o.Catalog, silent}
	})
	pick := func() (int, error) {
		picks, err := h.e.Picks(context.Background(), &core.User{ID: 42}, map[string]float64{"watchlist": 100}, 50)
		return len(picks), err
	}
	silent[core.ShowKey(990205)] = true
	if n, err := pick(); err != nil || n != series {
		t.Fatalf("one silent series: %d picks, %v", n, err)
	}
	for i := range series {
		silent[core.ShowKey(int64(990200+i))] = true
	}
	if n, err := pick(); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("a silent provider: %d picks, %v", n, err)
	}
	picks, err := h.e.Picks(core.WithPartialPicks(context.Background()), &core.User{ID: 42}, map[string]float64{"watchlist": 100}, 50)
	if err != nil || len(picks) != 1 {
		t.Fatalf("what there is: %d picks, %v", len(picks), err)
	}
}

type silentSeries struct {
	core.Catalog
	silent map[core.RatingKey]bool
}

func (c silentSeries) Children(_ context.Context, key core.RatingKey) ([]core.Title, error) {
	if c.silent[key] {
		return nil, core.ErrNotAvailable
	}
	return []core.Title{{Key: core.EpisodeKey(key.TMDB(), 1, 1), Type: core.TypeEpisode, ShowKey: key, Season: 1, Episode: 1, Released: testNow.AddDate(-1, 0, 0)}}, nil
}

// Somebody whose recommendations were never worked out gets what is there at once, and
// then all of it. Nothing of that stays in memory.
func TestPersonalPicksBeginWithoutTheModel(t *testing.T) {
	film := core.Title{Key: core.MovieKey(990301), Type: core.TypeMovie, Title: "Film"}
	h := newHarness(t, func(o *Options) {
		o.PersonalWatchlist = func(context.Context, *core.User) ([]core.Title, error) { return []core.Title{film}, nil }
	})
	var first []core.PersonalPick
	calls, had := 0, false
	ctx := core.WithFirstPicks(context.Background(), func(picks []core.PersonalPick) {
		first, had = picks, h.e.hasModel(42)
		calls++
	})
	picks, err := h.e.Picks(ctx, &core.User{ID: 42}, map[string]float64{"picked": 50, "watchlist": 50}, 60)
	if err != nil || calls != 1 || had || !slices.ContainsFunc(first, func(p core.PersonalPick) bool { return p.Title.Key == film.Key }) {
		t.Fatalf("%d first picks in %d calls, with the model %t, %v", len(first), calls, had, err)
	}
	if len(first) > firstPicks || len(picks) < len(first) {
		t.Errorf("%d first picks, %d in all", len(first), len(picks))
	}
}

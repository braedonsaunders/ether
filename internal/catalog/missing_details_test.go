package catalog

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// detailProvider tells when it is asked and answers what answer gives.
type detailProvider struct {
	TMDB
	calls  atomic.Int32
	asked  chan struct{}
	answer func(ctx context.Context) error
}

func (p *detailProvider) called(ctx context.Context) error {
	p.calls.Add(1)
	p.asked <- struct{}{}
	return p.answer(ctx)
}

func (p *detailProvider) MovieDetails(ctx context.Context, id int64) (*tmdb.MovieDetails, error) {
	return &tmdb.MovieDetails{Movie: tmdb.Movie{ID: id, Title: "Film", ReleaseDate: "2001-06-03"}}, p.called(ctx)
}

func (p *detailProvider) TVDetails(ctx context.Context, id int64) (*tmdb.TVDetails, error) {
	return &tmdb.TVDetails{TVShow: tmdb.TVShow{ID: id, Name: "Show", FirstAirDate: "2001-06-03"}}, p.called(ctx)
}

func missingDetails(t *testing.T, answer func(context.Context) error) (*Catalog, *detailProvider) {
	t.Helper()
	p := &detailProvider{asked: make(chan struct{}, 1<<10), answer: answer}
	c, err := New(store.OpenTest(t), p, config.Catalog{Language: "en-US", Region: "US"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return c, p
}

// storeShow stores a show without details, with an episode if it has one.
func storeShow(t *testing.T, c *Catalog, id int64, episode bool) core.RatingKey {
	t.Helper()
	day := time.Date(2001, 6, 3, 0, 0, 0, 0, time.UTC)
	rows := []core.Title{{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Show", IDs: core.IDs{TMDB: id}, Released: day}}
	if episode {
		rows = append(rows, core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: core.ShowKey(id), Season: 1, Episode: 1, Released: day})
	}
	for _, x := range rows {
		if err := c.UpsertTitle(t.Context(), x, false); err != nil {
			t.Fatal(err)
		}
	}
	return core.ShowKey(id)
}

// Whoever asks waits for the fetch that is under way, and their one time ends every wait,
// whatever is stored of the title or remembered from a list. Details that are there, or that
// cannot be asked for, are not missing.
func TestFetchMissingDetailsWaitsForOneFetch(t *testing.T) {
	for name, key := range map[string]func(*testing.T, *Catalog) core.RatingKey{
		"a film without a row": func(*testing.T, *Catalog) core.RatingKey { return core.MovieKey(11) },
		"a film from a list": func(t *testing.T, c *Catalog) core.RatingKey {
			film := core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: 11}, Released: time.Date(2001, 6, 3, 0, 0, 0, 0, time.UTC)}
			if err := c.UpsertTitle(t.Context(), film, false); err != nil {
				t.Fatal(err)
			}
			c.rememberListSummaries([]core.Title{film})
			return film.Key
		},
		"a show without a row":    func(*testing.T, *Catalog) core.RatingKey { return core.ShowKey(21) },
		"a show without episodes": func(t *testing.T, c *Catalog) core.RatingKey { return storeShow(t, c, 21, false) },
		"a show with episodes":    func(t *testing.T, c *Catalog) core.RatingKey { return storeShow(t, c, 21, true) },
	} {
		t.Run(name, func(t *testing.T) {
			answered := make(chan struct{})
			c, p := missingDetails(t, func(ctx context.Context) error {
				select {
				case <-answered:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			key := key(t, c)
			fetch := func(ctx context.Context) chan struct{} {
				done := make(chan struct{})
				go func() { defer close(done); c.fetchMissingDetails(ctx, key) }()
				return done
			}
			ended, end := context.WithCancel(t.Context())
			first := fetch(ended)
			<-p.asked
			select {
			case <-first:
				t.Fatal("did not wait")
			default:
			}
			end()
			<-first
			if n := p.calls.Load(); n != 1 {
				t.Errorf("asked %d times", n)
			}
			second := fetch(t.Context()) // the first one's fetch goes on
			close(answered)
			<-second
			var detail int
			if err := c.db.QueryRowContext(t.Context(), `SELECT detail FROM catalog_titles WHERE key=?`, int64(key)).Scan(&detail); err != nil || detail != 1 {
				t.Errorf("details %d, %v", detail, err)
			}
			asked := p.calls.Load()
			if c.fetchMissingDetails(t.Context(), key) || c.fetchMissingDetails(ended, core.MovieKey(12)) || p.calls.Load() != asked {
				t.Error("missing with its details, or where the read fails")
			}
		})
	}
}

// While every place for a fetch is taken nothing is fetched, and the wait ends with its time.
func TestFetchMissingDetailsWithEveryPlaceTaken(t *testing.T) {
	c, p := missingDetails(t, func(context.Context) error { return nil })
	c.hydrateMu.Lock()
	c.hydrating = map[string]*hydration{}
	for id := range int64(hydrateLimit) {
		c.hydrating[movieRefreshKey(1000+id)] = &hydration{done: make(chan struct{}), published: make(chan struct{})}
	}
	c.hydrateMu.Unlock()
	for _, key := range []core.RatingKey{core.MovieKey(11), core.ShowKey(21), storeShow(t, c, 22, true)} {
		if !c.FetchMissingDetails(t.Context(), key) { // comes back
			t.Errorf("%d: not missing", key)
		}
	}
	if n := p.calls.Load(); n != 0 {
		t.Errorf("asked %d times", n)
	}
	c.hydrateMu.Lock()
	c.hydrating = map[string]*hydration{}
	c.hydrateMu.Unlock()
}

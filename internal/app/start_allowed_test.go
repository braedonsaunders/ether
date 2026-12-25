package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// openRules is what opening a title asks of the catalogue.
type openRules struct{ *catalog.Catalog }

func (r openRules) Allowed(u *core.User, t *core.Title) bool { return r.VisibleForViewer(u, t) }

// A title that the catalogue knows little of starts for whom it opens for: its details are
// fetched where they decide, and while they cannot be had it is refused to a viewer with
// limits of their own and to no other. What the catalogue does not hold has no rules.
func TestStartAllowedByWhatIsKnown(t *testing.T) {
	ctx := t.Context()
	down, fetches := new(atomic.Bool), new(atomic.Int32)
	details := map[string]string{
		"/movie/11":       `{"id":11,"title":"Quiet Year","release_date":"2001-02-03","status":"Released","genres":[{"id":18,"name":"Drama"}],"release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"certification":"PG","type":3}]}]}}`,
		"/movie/12":       `{"id":12,"title":"Night House","release_date":"2001-02-03","status":"Released","genres":[{"id":27,"name":"Horror"}],"release_dates":{"results":[{"iso_3166_1":"US","release_dates":[{"certification":"PG","type":3}]}]}}`,
		"/tv/21":          `{"id":21,"name":"Quiet Street","first_air_date":"2001-02-03","status":"Ended","genres":[{"id":18,"name":"Drama"}],"seasons":[{"id":211,"season_number":1,"episode_count":1,"air_date":"2001-02-03"}],"content_ratings":{"results":[{"iso_3166_1":"US","rating":"TV-PG"}]}}`,
		"/tv/22":          `{"id":22,"name":"Night Street","first_air_date":"2001-02-03","status":"Ended","genres":[{"id":27,"name":"Horror"}],"seasons":[{"id":221,"season_number":1,"episode_count":1,"air_date":"2001-02-03"}],"content_ratings":{"results":[{"iso_3166_1":"US","rating":"TV-PG"}]}}`,
		"/tv/21/season/1": `{"id":211,"season_number":1,"episodes":[{"id":2111,"name":"Pilot","season_number":1,"episode_number":1,"air_date":"2001-02-03"}]}`,
		"/tv/22/season/1": `{"id":221,"season_number":1,"episodes":[{"id":2211,"name":"Pilot","season_number":1,"episode_number":1,"air_date":"2001-02-03"}]}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		body, ok := details[r.URL.Path]
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = `{}`
		}
		_, _ = fmt.Fprint(w, body)
	}))
	defer server.Close()

	owner, ordinary := &core.User{ID: 1, IsOwner: true}, &core.User{ID: 2}
	own, capped, sections := &core.User{ID: 3}, &core.User{ID: 4, MaxContentRating: "R"}, &core.User{ID: 5, AllowedLibraries: []core.LibraryID{core.LibraryMovies, core.LibraryShows}}
	everyone := map[string]*core.User{"the owner": owner, "a viewer": ordinary, "one with own rules": own, "one with a highest rating": capped, "one with some libraries": sections}
	limited := map[string]bool{"one with own rules": true, "one with a highest rating": true, "one with some libraries": true}

	film := func(id int64, genres ...string) core.Title {
		return core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", IDs: core.IDs{TMDB: id}, Year: 2001, Released: time.Date(2001, 6, 3, 0, 0, 0, 0, time.UTC), Genres: genres}
	}
	show := func(id int64, genres ...string) core.Title {
		x := film(id, genres...)
		x.Key, x.Type = core.ShowKey(id), core.TypeShow
		return x
	}
	episode := func(id int64) core.Title {
		x := film(id)
		x.Key, x.Type, x.ShowKey, x.Season, x.Episode = core.EpisodeKey(id, 1, 1), core.TypeEpisode, core.ShowKey(id), 1, 1
		return x
	}
	type row struct {
		title    core.Title
		detailed bool
	}
	for _, tc := range []struct {
		name    string
		title   core.Title
		rows    []row
		down    bool
		starts  bool
		limited bool // for a viewer with limits of their own
		outside bool // of the catalogue, so there is nothing to compare with
	}{
		{name: "a film with its details", title: film(11, "Drama"), rows: []row{{film(11, "Drama"), true}}, down: true, starts: true, limited: true},
		{name: "a hidden film with its details", title: film(12, "Horror"), rows: []row{{film(12, "Horror"), true}}, down: true},
		{name: "a film just added", title: film(11), rows: []row{{film(11), false}}, starts: true, limited: true},
		{name: "a film just added, its details out of reach", title: film(11), rows: []row{{film(11), false}}, down: true, starts: true},
		{name: "a film without a row", title: film(11), starts: true, limited: true},
		{name: "an episode with its details", title: episode(21), rows: []row{{show(21, "Drama"), true}, {episode(21), true}}, down: true, starts: true, limited: true},
		{name: "an episode of a hidden show", title: episode(22), rows: []row{{show(22, "Horror"), true}, {episode(22), true}}, down: true},
		{name: "an episode of a show just added", title: episode(21), rows: []row{{show(21), false}, {episode(21), false}}, starts: true, limited: true},
		{name: "an episode of a show just added, its details out of reach", title: episode(21), rows: []row{{show(21), false}, {episode(21), false}}, down: true, starts: true},
		{name: "an episode whose show cannot be read", title: episode(21), rows: []row{{episode(21), true}}, down: true},
		{name: "an item of a plugin", title: core.Title{Key: core.PluginKey(7), Type: core.TypeMovie, Title: "Item", Genres: []string{"Horror"}}, down: true, starts: true, limited: true, outside: true},
		{name: "a file of a personal library", title: core.Title{Key: core.LocalKey(7), Type: core.TypeMovie, Title: "File", Genres: []string{"Horror"}}, down: true, starts: true, limited: true, outside: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, viewer := range everyone {
				down.Store(tc.down)
				client := tmdb.New("key", quietLog(), tmdb.WithBaseURL(server.URL), tmdb.WithCacheTTL(0), tmdb.WithMaxRetries(0))
				defer client.Close()
				db := store.OpenTest(t)
				c, err := catalog.New(db, client, config.Catalog{Language: "en-US", Region: "US"}, quietLog())
				if err != nil {
					t.Fatal(err)
				}
				hidden := []core.LibraryExclusion{hideGenre("movie", "Horror"), hideGenre("show", "Horror")}
				if err := c.SetLibraryPolicies(ctx, catalog.LibraryPolicies{MovieRules: hidden[:1], ShowRules: hidden[1:]}); err != nil {
					t.Fatal(err)
				}
				if err := c.PutViewerRules(ctx, own.ID, catalog.ViewerRules{Mode: "custom", VisibilityDefault: "show", Exclusions: hidden}); err != nil {
					t.Fatal(err)
				}
				for _, x := range tc.rows {
					if x.detailed {
						x.title.ContentRating = "PG"
					}
					put := c.UpsertDetailedTitle
					if !x.detailed {
						put = func(ctx context.Context, title core.Title) error { return c.UpsertTitle(ctx, title, false) }
					}
					if err := put(ctx, x.title); err != nil {
						t.Fatal(err)
					}
				}
				a := &App{catalog: c}
				title := tc.title
				if len(tc.rows) > 0 && tc.rows[0].detailed {
					title.ContentRating = "PG"
				}
				// Details that are known have decided, also where they are old.
				if _, err := db.ExecContext(ctx, `UPDATE catalog_titles SET detail_at=1 WHERE detail=1`); err != nil {
					t.Fatal(err)
				}
				fetches.Store(0)
				err = a.startAllowed(ctx, viewer, &title)
				if n := fetches.Load(); n > 0 && len(tc.rows) > 0 && tc.rows[0].detailed && tc.rows[0].title.Key == cmp.Or(title.ShowKey, title.Key) {
					t.Errorf("%s: fetched %d times", name, n)
				}
				want := tc.starts && (tc.limited || !limited[name])
				if (err == nil) != want || err != nil && !errors.Is(err, core.ErrNotFound) {
					t.Errorf("%s: %v, want it to start: %v", name, err, want)
				}
				if tc.outside {
					continue
				}
				opened, readErr := c.Get(ctx, title.Key)
				if opens := readErr == nil && (frontend.Visibility{Policy: openRules{c}, GetTitle: c.Get}).Playable(ctx, viewer, opened); readErr == nil && opens != (err == nil) {
					t.Errorf("%s: it opens: %v, it starts: %v", name, opens, err == nil)
				}
			}
		})
	}
}

// What a rule hides from browsing alone can be opened, and so it starts.
func TestStartAllowedWhenHiddenFromBrowsing(t *testing.T) {
	c, err := catalog.New(store.OpenTest(t), nil, config.Catalog{Language: "en-US"}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Night House", Year: 2001, Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC), Genres: []string{"Horror"}}
	if err := c.UpsertTitle(t.Context(), title, true); err != nil {
		t.Fatal(err)
	}
	for scope, starts := range map[string]bool{"": false, "discovery": true} {
		rule := hideGenre("movie", "Horror")
		rule.Scope = scope
		if err := c.SetLibraryPolicies(t.Context(), catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{rule}}); err != nil {
			t.Fatal(err)
		}
		if err := (&App{catalog: c}).startAllowed(t.Context(), &core.User{ID: 2}, &title); (err == nil) != starts {
			t.Errorf("scope %q: %v, want it to start: %v", scope, err, starts)
		}
	}
}

// Who has no rule is asked nothing: a start reads nothing, so it does not fail with the
// database either.
func TestStartAllowedWithoutRules(t *testing.T) {
	db := store.OpenTest(t)
	open := func() *App {
		c, err := catalog.New(db, nil, config.Catalog{Language: "en-US"}, quietLog())
		if err != nil {
			t.Fatal(err)
		}
		return &App{catalog: c}
	}
	day := time.Date(2001, 6, 3, 0, 0, 0, 0, time.UTC)
	film := core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Film", Released: day}
	show := core.Title{Key: core.ShowKey(21), Type: core.TypeShow, Title: "Show", Released: day}
	episode := core.Title{Key: core.EpisodeKey(21, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: show.Key, Season: 1, Episode: 1, Released: day}
	for _, x := range []core.Title{film, show, episode} {
		if err := open().catalog.UpsertDetailedTitle(t.Context(), x); err != nil {
			t.Fatal(err)
		}
	}
	ended, end := context.WithCancel(t.Context())
	end()
	for _, rule := range []string{"", "browsing", "everywhere"} {
		for _, title := range []core.Title{film, episode} {
			for _, viewer := range []*core.User{{ID: 1, IsOwner: true}, {ID: 2}, {ID: 5, AllowedLibraries: []core.LibraryID{core.LibraryMovies, core.LibraryShows}}} {
				a := open() // has read no title yet
				if rule != "" {
					hidden := []core.LibraryExclusion{hideGenre("movie", "Horror"), hideGenre("show", "Horror")}
					for i := range hidden {
						hidden[i].Scope = map[string]string{"browsing": "discovery"}[rule]
					}
					if err := a.catalog.SetLibraryPolicies(t.Context(), catalog.LibraryPolicies{MovieRules: hidden[:1], ShowRules: hidden[1:]}); err != nil {
						t.Fatal(err)
					}
				}
				ctx, stats := store.WithQueryStats(ended)
				err := a.startAllowed(ctx, viewer, &title)
				if rule != "everywhere" && (err != nil || stats.Queries() != 0) {
					t.Errorf("rule %q, viewer %d, %d: %v after %d statements", rule, viewer.ID, title.Key, err, stats.Queries())
				}
				ctx, stats = store.WithQueryStats(t.Context())
				if err := a.startAllowed(ctx, viewer, &title); rule == "everywhere" && title.ShowKey != 0 && (err != nil && viewer.ID != 5 || stats.Queries() == 0) {
					t.Errorf("with a rule, viewer %d, %d: %v after %d statements", viewer.ID, title.Key, err, stats.Queries())
				}
			}
		}
	}
}

// A no to a title with its details stands: one read shows that nothing is missing, and the
// rules are not asked again.
func TestStartAllowedAsksOnceWithDetails(t *testing.T) {
	c, err := catalog.New(store.OpenTest(t), nil, config.Catalog{Language: "en-US"}, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Night House", Year: 2001, Released: time.Date(2001, 2, 3, 0, 0, 0, 0, time.UTC), Genres: []string{"Horror"}}
	if err := c.UpsertDetailedTitle(t.Context(), title); err != nil {
		t.Fatal(err)
	}
	if err := c.SetLibraryPolicies(t.Context(), catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{hideGenre("movie", "Horror")}}); err != nil {
		t.Fatal(err)
	}
	ctx, stats := store.WithQueryStats(t.Context())
	if err := (&App{catalog: c}).startAllowed(ctx, &core.User{ID: 2}, &title); !errors.Is(err, core.ErrNotFound) || stats.Queries() != 1 {
		t.Errorf("%v after %d statements", err, stats.Queries())
	}
}

package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// The name of the titles is another one after a change that a page has to be checked for,
// and the same after everything else that happens all the time.
func TestTheNameOfTheTitlesMovesWithTheirRatings(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	film := core.Title{Key: core.MovieKey(7), Type: core.TypeMovie, Title: "Film", Year: 2001, ContentRating: "PG", Rating: 7, Popularity: 5,
		IDs: core.IDs{TMDB: 7}, Released: time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)}
	write := func(change func(*core.Title)) {
		t.Helper()
		change(&film)
		if err := a.catalog.UpsertTitle(ctx, film, true); err != nil {
			t.Fatal(err)
		}
	}
	write(func(*core.Title) {})
	name := func() string {
		t.Helper()
		name, err := a.savedPageTitles(ctx)
		if err != nil || name == "" {
			t.Fatalf("no name: %v", err)
		}
		return name
	}
	last := name()
	for _, step := range []struct {
		what  string
		do    func()
		moves bool
	}{
		{"nothing", func() {}, false},
		{"another popularity and picture", func() { write(func(t *core.Title) { t.Popularity, t.PosterPath = 9, "/new.jpg" }) }, false},
		{"a play", func() {
			if err := a.state.Progress(ctx, 1, film.Key, time.Minute, time.Hour, "playing"); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a higher rating", func() { write(func(t *core.Title) { t.ContentRating = "R" }) }, true},
		{"another genre, which no rule asks for", func() { write(func(t *core.Title) { t.Genres = []string{"Horror"} }) }, false},
		{"a label", func() {
			if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_owner_tags(key,tag) VALUES(?,'not for kids')`, int64(film.Key)); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"the title is gone", func() {
			if _, err := a.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE key=?`, int64(film.Key)); err != nil {
				t.Fatal(err)
			}
		}, true},
	} {
		step.do()
		now := name()
		if moved := now != last; moved != step.moves {
			t.Errorf("%s: %q after %q", step.what, now, last)
		}
		last = now
	}
}

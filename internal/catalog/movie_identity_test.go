package catalog

import (
	"log/slog"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMovieTitleConflictWritten(t *testing.T) {
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	the, beast := core.MovieKey(1), core.MovieKey(2)
	for _, film := range []core.Title{
		{Key: the, Title: "The Beast", OriginalTitle: "La Bête", Year: 2023, AlternativeTitles: []string{"Beast in the Garden", "The Monster"}},
		{Key: beast, Title: "Beast", Year: 2022},
		{Key: core.MovieKey(3), Title: "The Beast", Year: 2022},
		{Key: core.MovieKey(4), Title: "Die Bestie", OriginalTitle: "Garden", Year: 2024},
		{Key: core.MovieKey(5), Title: "The Garden", EnglishTitle: "Monster", Year: 2024},
		{Key: core.MovieKey(6), Title: "The Gardener", Year: 2021},
	} {
		film.Type = core.TypeMovie
		if err := c.UpsertDetailedTitle(t.Context(), film); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		wanted core.RatingKey
		name   string
		year   int
		want   bool
	}{
		{the, "Beast", 2022, true},
		{the, "The Beast", 2022, false}, // its own name, whoever else has it
		{the, "A Beast", 2022, false},   // no film is called so
		{the, "Beast", 2023, false},
		{the, "Bete", 2023, false},
		{beast, "The Beast", 2023, true},
		{beast, "The Beast", 2022, true},
		{beast, "Beast", 2022, false},
		// Two films of a year have the name, and only one is called exactly so.
		{core.MovieKey(4), "The Garden", 2024, true},
		{core.MovieKey(5), "Garden", 2024, true},
		{the, "Monster", 2024, true}, // by its other names
		// A name that is not the film's at all is another's with any article, as before.
		{the, "Gardener", 2021, true},
		{the, "The Gardener", 2021, true},
		{the, "Gardener", 2020, false},
		{the, "La Bete AKA Beast", 2022, false}, // one of its names is the film's as it is written
	} {
		if got, err := c.MovieTitleConflict(t.Context(), tc.wanted, tc.name, tc.year); err != nil || got != tc.want {
			t.Errorf("film %d, %q %d: %t, %v", tc.wanted, tc.name, tc.year, got, err)
		}
	}
}

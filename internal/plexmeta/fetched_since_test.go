package plexmeta

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestFetchedSinceKnowsWhatPlexSaidOfAPage(t *testing.T) {
	db := store.OpenTest(t)
	s := New(db, Options{})
	at := time.Unix(1_700_000_000, 0)
	for i := range int64(20) {
		if err := s.store(t.Context(), core.MovieKey(i+1), "plex://movie/x", Overlay{ContentRating: "R"}, at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	page := []core.RatingKey{core.MovieKey(3), core.MovieKey(9)}
	for after, want := range map[time.Duration]bool{0: true, 8 * time.Minute: true, 9 * time.Minute: false, time.Hour: false} {
		got, err := s.FetchedSince(t.Context(), at.Add(after), page)
		if err != nil || got != want {
			t.Errorf("since %v: %t, want %t (%v)", after, got, want, err)
		}
	}
	for limit, want := range map[string]int{"PG-13": 2, "R": 0} {
		if got, err := s.RatedAbove(t.Context(), append(page, core.MovieKey(99)), limit); err != nil || len(got) != want {
			t.Errorf("above %s: %v, want %d (%v)", limit, got, want, err)
		}
	}
}

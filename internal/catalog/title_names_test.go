package catalog_test

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Names cost the same queries for one title as for a hundred, and an
// unreleased title is named too.
func TestTitleNames(t *testing.T) {
	ctx, released := t.Context(), time.Date(2099, 5, 1, 0, 0, 0, 0, time.UTC)
	cat := newTestCatalog(t, nil)
	var keys []core.RatingKey
	for i := range 100 {
		key := core.MovieKey(int64(1000 + i))
		keys = append(keys, key)
		if err := cat.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Year: 2031, Released: released}, false); err != nil {
			t.Fatal(err)
		}
	}
	episode := core.EpisodeKey(77, 2, 3)
	if err := cat.UpsertTitle(ctx, core.Title{Key: episode, Type: core.TypeEpisode, ShowKey: core.ShowKey(77), ShowTitle: "Show", Season: 2, Episode: 3, Title: "Pilot"}, false); err != nil {
		t.Fatal(err)
	}
	read := func(keys []core.RatingKey) ([]core.Title, int64) {
		qctx, stats := store.WithQueryStats(ctx)
		names, err := cat.TitleNames(qctx, keys)
		if err != nil {
			t.Fatal(err)
		}
		return names, stats.Queries()
	}
	one, q1 := read(keys[:1])
	all, q100 := read(keys)
	if len(one) != 1 || len(all) != 100 || q1 != q100 || one[0].Title != "Film" || one[0].Year != 2031 || !one[0].Released.Equal(released) || one[0].Type != core.TypeMovie {
		t.Fatalf("one %+v (%d queries), %d names (%d queries)", one, q1, len(all), q100)
	}
	if got, _ := read([]core.RatingKey{episode}); len(got) != 1 || got[0].ShowTitle != "Show" || got[0].Season != 2 || got[0].Episode != 3 {
		t.Fatalf("episode %+v", got)
	}
}

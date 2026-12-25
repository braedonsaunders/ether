package collections

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The names of collections are those that reading each of them has, and only of those that
// the viewer may see. What only the titles tell is left to them.
func TestCollectionNames(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		title := core.Title{Key: core.MovieKey(int64(1 + i)), Type: core.TypeMovie, Title: "Film", Year: 1999, Released: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)}
		if i > 2 {
			title.Key, title.Type = core.ShowKey(int64(1+i)), core.TypeShow
		}
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	svc, err := New(db, cat, slog.Default(), WithLiveTTL(0))
	if err != nil {
		t.Fatal(err)
	}
	year, _ := json.Marshal(1990)
	create := func(name, media string) core.RatingKey {
		t.Helper()
		c, err := svc.CreateSpec(ctx, core.CollectionSpec{Name: name, MediaType: media, Sources: []core.CollectionSource{{Kind: "catalog"}}, Match: "all",
			Rules: []core.CollectionRule{{Field: "year", Op: "gte", Value: year}}, Sort: "popularity", SortDesc: true, Refresh: "daily", LocalOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		id, err := strconv.ParseInt(c.ID, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return core.SmartKey(id)
	}
	films, shows, both, mine := create("Films", "movie"), create("Shows", "show"), create("Both", "mixed"), create("Mine", "movie")
	if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET owner_user_id=1 WHERE id=?`, mine.TMDB()); err != nil {
		t.Fatal(err)
	}
	half := core.SectionCollectionKey(both, core.TypeShow)
	keys := []core.RatingKey{films, shows, both, half, mine, core.SmartKey(99999), core.CollectionKey(5)}
	for viewer, want := range map[int64][]core.RatingKey{1: {films, shows, half, mine}, 2: {films, shows, half}} {
		user := &core.User{ID: viewer, IsOwner: viewer == 1}
		got, err := svc.CollectionNames(ctx, user, keys)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Errorf("viewer %d is told of %d collections, want %d", viewer, len(got), len(want))
		}
		for _, key := range want {
			whole, err := svc.Get(ctx, user, key)
			if err != nil {
				t.Fatal(err)
			}
			if c, there := got[key]; !there || c.Title != whole.Title || c.Type != whole.Type || c.OwnerUserID != whole.OwnerUserID {
				t.Errorf("viewer %d: %+v, want %q %s of %d", viewer, c, whole.Title, whole.Type, whole.OwnerUserID)
			}
		}
	}
}

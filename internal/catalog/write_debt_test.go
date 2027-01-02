package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Whoever opens a long series or a list for the first time doesn't wait for the disk to
// have what the background wrote, nor does a write that a refresh began and somebody has
// joined. The sync does.
func TestOnlyTheSyncWaitsForTheDisk(t *testing.T) {
	var paid atomic.Int64
	defer func(pay func(context.Context, *sql.DB) (int, error)) { payForWrites = pay }(payForWrites)
	payForWrites = func(context.Context, *sql.DB) (int, error) { paid.Add(1); return 0, nil }
	c, err := New(store.OpenTest(t), nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite only")
	}
	show := core.ShowKey(900)
	if err := c.UpsertTitle(t.Context(), core.Title{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 900}, Title: "Series", Released: time.Unix(1, 0)}, true); err != nil {
		t.Fatal(err)
	}
	var episodes, films []core.Title
	for i := range 40 {
		episodes = append(episodes, core.Title{Key: core.EpisodeKey(900, 1, i+1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: i + 1, Title: fmt.Sprint("Part ", i)})
		films = append(films, core.Title{Key: core.MovieKey(int64(7000 + i)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(7000 + i)}, Title: fmt.Sprint("Film ", i), Released: time.Unix(1, 0)})
	}
	background := store.WithSQLiteBackgroundWriter(t.Context())
	for name, ctx := range map[string]context.Context{"a person": t.Context(), "a refresh": background} {
		if err := c.upsertSeasonRows(ctx, episodes, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
		if err := c.UpsertCollectionTitles(ctx, films); err != nil {
			t.Fatal(err)
		}
		if n := paid.Swap(0); n != 0 {
			t.Errorf("%s waited %d times for the disk", name, n)
		}
	}
	if err := c.UpsertCollectionTitles(context.WithValue(background, restingWriteKey{}, true), films); err != nil {
		t.Fatal(err)
	}
	if paid.Load() == 0 {
		t.Error("the sync doesn't wait for the disk")
	}
}

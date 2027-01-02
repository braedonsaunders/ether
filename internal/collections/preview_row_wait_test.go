package collections

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// An app leaves out a row that is slow to read and has it on its next read.
// The console's preview has no next read, so it waits for the row.
func TestPreviewWaitsForASlowRow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, slog.Default(), catalog.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	clock := now
	seedParityCatalogue(t, ctx, cat, &clock, now, 100)
	svc, err := New(db, cat, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	row, err := svc.CreateSpec(ctx, core.CollectionSpec{Name: "Slow", MediaType: "movie", Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{core.MovieKey(1).String(), core.MovieKey(2).String()}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func(d time.Duration) { homeRowWait = d }(homeRowWait)
	homeRowWait = 0 // every row takes longer than this
	viewer := &core.User{ID: 1, IsOwner: true}
	none := func(context.Context, *core.User, []core.Title) (map[core.RatingKey]bool, error) { return nil, nil }
	for name, read := range map[string]func(context.Context) (*core.CollectionRow, error){
		"whole": func(ctx context.Context) (*core.CollectionRow, error) {
			return svc.LayoutPublishedRow(ctx, viewer, core.HubContext{}, row.ID)
		},
		"without watched titles": func(ctx context.Context) (*core.CollectionRow, error) {
			got, _, err := svc.LayoutUnwatchedHomeRow(ctx, viewer, row.ID, none)
			return got, err
		},
	} {
		if _, err := read(ctx); err == nil {
			t.Errorf("%s: an app waited for the row", name)
		}
		if got, err := read(core.WithUnhurriedRows(ctx)); err != nil || got == nil || len(got.Hub.Items) == 0 {
			t.Errorf("%s: the preview has no row with titles: %v", name, err)
		}
	}
}

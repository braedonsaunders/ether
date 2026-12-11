package watchlist

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeNotConnectedErr struct{}

func (fakeNotConnectedErr) Error() string      { return "not connected" }
func (fakeNotConnectedErr) NotConnected() bool { return true }

type fakeMDBListSource struct {
	items map[int64][]core.Title
	calls int
}

func (f *fakeMDBListSource) Watchlist(_ context.Context, userID int64, _ int) ([]core.Title, error) {
	f.calls++
	ts, ok := f.items[userID]
	if !ok {
		return nil, fakeNotConnectedErr{}
	}
	return ts, nil
}

func TestSyncViewerMDBListSourceAndToggle(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

	movie := core.Title{
		Key:      core.MovieKey(424242),
		Type:     core.TypeMovie,
		Title:    "MDBList Film",
		Year:     2025,
		Released: now.Add(-30 * 24 * time.Hour),
	}
	src := &fakeMDBListSource{
		items: map[int64][]core.Title{
			1: {movie},
		},
	}
	svc := New(db, Options{
		MDBList: src,
		Now:     func() time.Time { return now },
	})

	// Default settings enable MDBList for backward compatibility.
	cfg, err := svc.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MDBListEnabled() || cfg.MDBList == nil || !*cfg.MDBList {
		t.Fatalf("expected default MDBList enabled, got %+v", cfg.MDBList)
	}
	if err := svc.SaveSettings(ctx, Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}

	// Owner syncs MDBList items cleanly.
	owner := &core.User{ID: 1, IsOwner: true}
	if err := svc.Sync(ctx, owner); err != nil {
		t.Fatalf("Sync(owner) = %v", err)
	}
	items, err := svc.Items(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Title.Key != movie.Key {
		t.Fatalf("owner items = %+v, want [%d]", items, movie.Key)
	}

	// Unlinked viewer returns NotConnected without failing sync.
	friend := &core.User{ID: 2}
	if err := svc.Sync(ctx, friend); err != nil {
		t.Fatalf("Sync(unlinked friend) = %v, want nil", err)
	}

	// Explicitly disabling MDBList skips calling the source.
	disabled := false
	if err := svc.SaveSettings(ctx, Settings{Enabled: true, MDBList: &disabled, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	before := src.calls
	if err := svc.Sync(ctx, owner); err != nil {
		t.Fatalf("Sync(disabled) = %v", err)
	}
	if src.calls != before {
		t.Fatalf("MDBList source called %d times while disabled", src.calls-before)
	}
}

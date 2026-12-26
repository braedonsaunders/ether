package experience

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// Vela's Home came without Live TV because its channels could not be read once. Opened
// again a moment later it is the same page, and after a quarter of a minute the channels are
// there, though nothing has told Home that anything is ready. A database that was only busy
// is no different.
func TestFailedSourceIsAskedAgainSoon(t *testing.T) {
	for name, failure := range map[string]error{"failed": errors.New("cannot unmarshal number"), "busy": core.ErrPreparing} {
		t.Run(name, func(t *testing.T) {
			db := store.OpenTest(t)
			now := time.Now()
			options := relayOptions(db, &now, 100, true, nil)
			options.VelaRowKey = make([]byte, 32)
			receipts, err := NewReceipts(options)
			if err != nil {
				t.Fatal(err)
			}
			var live error
			made := 0
			service, err := NewRowViewService(RowViewOptions{DB: db, TTL: 15 * time.Minute, Now: func() time.Time { return now }, Active: options.Active, Receipts: receipts,
				Build: func(ctx context.Context, r frontend.RowViewRequest) ([]RowViewSnapshot, error) {
					made++
					snap := func(id string) RowViewSnapshot {
						return RowViewSnapshot{Row: frontend.Row{ID: id, Kind: "taste"}, Placement: r.Placement, Entries: []core.NeutralEntryRef{{Kind: "title", ID: core.MovieKey(1).String()}}}
					}
					if live == nil {
						return []RowViewSnapshot{snap("films"), snap("live")}, nil
					}
					calls := []string{}
					_, err := AdditionalRows{Playlists: additionalPlaylistFake{calls: &calls}, Live: failingLiveFake{err: live}, Now: func() time.Time { return now }}.
						Rows(ctx, frontend.RowRequest{Viewer: r.Viewer, Placement: r.Placement, Limit: 12})
					return []RowViewSnapshot{snap("films")}, err
				},
				ValidRow: func(context.Context, *core.User, core.Device, core.Protocol, RowViewSnapshot) bool { return true },
				ResolveEntry: func(context.Context, *core.User, core.Device, core.Protocol, core.NeutralEntryRef) (frontend.RowEntry, error) {
					return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.MovieKey(1)}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			opened := func(after time.Duration, wantRows, wantMade int) {
				t.Helper()
				now = now.Add(after)
				views, err := service.ListRowViews(t.Context(), frontend.RowViewRequest{Viewer: &core.User{ID: 1}, Device: core.Device{ID: "phone"}, Protocol: "vela", Placement: frontend.PlacementHome})
				if err != nil || len(views) != wantRows || made != wantMade {
					t.Fatalf("after %s: %d rows, made %d times, %v; want %d and %d", after, len(views), made, err, wantRows, wantMade)
				}
			}
			live = failure
			opened(0, 1, 1)
			opened(time.Second, 1, 1)
			live = nil
			opened(frontend.FailedSourceRetry, 2, 2)
			opened(time.Minute, 2, 2)
		})
	}
}

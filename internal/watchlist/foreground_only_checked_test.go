package watchlist

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type foregroundOnlyResolver struct {
	core.Resolver
	calls int
}

func (f *foregroundOnlyResolver) Resolve(context.Context, core.ResolveRequest) (*core.Resolution, error) {
	f.calls++
	return nil, core.ErrForegroundOnly
}

func TestForegroundOnlyAdvancesCheckedAndPreservesAvailability(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available int64
	}{
		{name: "unavailable stays unavailable", available: 0},
		{name: "available stays available", available: 12345},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				s, _, _, _, _, now := setup(t)
				ctx := context.Background()
				u := &core.User{ID: 1, MaxContentRating: "PG"}
				if err := s.Sync(ctx, u); err != nil {
					t.Fatal(err)
				}
				key := core.MovieKey(1)
				if _, err := s.db.ExecContext(ctx, `DELETE FROM watchlist_items WHERE user_id=? AND item_key<>?`, u.ID, key); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.ExecContext(ctx, `UPDATE watchlist_items SET checked=0, available=? WHERE user_id=? AND item_key=?`, tc.available, u.ID, key); err != nil {
					t.Fatal(err)
				}
				res := &foregroundOnlyResolver{}
				s.o.Resolver = res

				if err := s.Check(ctx, u); err != nil {
					t.Fatalf("first Check: %v", err)
				}
				if res.calls != 1 {
					t.Fatalf("first Check resolve calls = %d, want 1", res.calls)
				}
				var checked, avail int64
				if err := s.db.QueryRowContext(ctx, `SELECT checked, available FROM watchlist_items WHERE user_id=? AND item_key=?`, u.ID, key).Scan(&checked, &avail); err != nil {
					t.Fatal(err)
				}
				if checked != now.Unix() {
					t.Fatalf("checked = %d, want %d", checked, now.Unix())
				}
				if avail != tc.available {
					t.Fatalf("available = %d, want preserved value %d", avail, tc.available)
				}

				*now = now.Add(time.Hour)
				if err := s.Check(ctx, u); err != nil {
					t.Fatalf("second Check within CheckHours: %v", err)
				}
				if res.calls != 1 {
					t.Fatalf("second Check resolve calls = %d, want 1 (should honor CheckHours cooldown)", res.calls)
				}
			})
		})
	}
}

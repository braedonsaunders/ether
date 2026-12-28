package store

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Work that goes on in steps stands back for whoever waits, on any database, but not for
// longer than it is told, and not once somebody waits for this very work.
func TestGiveWayKnowsWhoWaits(t *testing.T) {
	for name, tc := range map[string]struct {
		people time.Duration // how long somebody waits
		needed time.Duration // when somebody waits for the work itself
		want   time.Duration
	}{
		"nobody waits":             {0, time.Hour, 0},
		"somebody waits":           {3 * time.Second, time.Hour, 3 * time.Second},
		"somebody always waits":    {time.Hour, time.Hour, 10 * time.Second},
		"somebody waits for it":    {time.Hour, 2 * time.Second, 2 * time.Second},
		"they wait for it at once": {time.Hour, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, start := new(sql.DB), time.Now()
				defer CountPeople(db, func() bool { return time.Since(start) < tc.people })()
				ctx := WithClientWaiting(t.Context(), func() bool { return time.Since(start) >= tc.needed })
				if err := GiveWay(ctx, db, 10*time.Second); err != nil || time.Since(start) != tc.want {
					t.Errorf("it stood back for %s, want %s, %v", time.Since(start), tc.want, err)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		db := new(sql.DB)
		var asked atomic.Int32
		forget := CountPeople(db, func() bool { asked.Add(1); return true })
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := GiveWay(ctx, db, time.Hour); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a stopping server went on waiting: %v", err)
		}
		forget()
		before := asked.Load()
		_ = GiveWay(t.Context(), nil, time.Hour)
		if asked.Load() != before {
			t.Error("a server that is gone is still asked")
		}
	})
}

package collections_test

import (
	"database/sql"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/store"
)

// What is due after a start stands back before each step for somebody who waits for a page,
// and all of it is done in the end. The collection that was never built comes first: Home
// leaves its row out until then.
func TestDueCollectionsStandBackForPeople(t *testing.T) {
	now := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e := newEnv(t, withOpts(collections.WithNow(clock)))
	db := e.db.(*sql.DB)
	var ids []int64
	for _, name := range []string{"First", "Second", "Never built"} {
		sp := spec(name, "movie", catalogSource(), rl("votes", "gte", 1000))
		sp.Refresh = "hourly"
		made, err := e.svc.CreateSpec(e.ctx, sp)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, mustInt(t, made.ID))
	}
	if _, err := db.ExecContext(e.ctx, `UPDATE collections_specs SET last_built_at=0, build_hash='' WHERE id=?`, ids[2]); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(2 * time.Hour)
	mu.Unlock()
	due := clock().Unix()

	// Somebody waits at each step for a few looks. What is built by then is noted.
	looks, steps := 0, 0
	var built []int64
	defer store.CountPeople(db, func() bool {
		looks++
		if looks%4 != 0 {
			return true
		}
		steps++
		for _, id := range ids {
			var at int64
			if err := db.QueryRowContext(e.ctx, `SELECT last_built_at FROM collections_specs WHERE id=?`, id).Scan(&at); err != nil {
				t.Error(err)
			}
			if at >= due && !slices.Contains(built, id) {
				built = append(built, id)
			}
		}
		return false
	})()
	e.svc.RunDue(e.ctx)
	if steps < len(ids) {
		t.Errorf("%d steps stood back, want at least one for each of %d collections", steps, len(ids))
	}
	if len(built) == 0 || built[0] != ids[2] {
		t.Errorf("built in the order %v, want %d first", built, ids[2])
	}
	for _, id := range ids {
		got, err := e.svc.GetSpec(e.ctx, strconv.FormatInt(id, 10))
		if err != nil || got.LastBuiltAt.Unix() < due {
			t.Errorf("collection %d was not built: %v, %v", id, got.LastBuiltAt, err)
		}
	}
}

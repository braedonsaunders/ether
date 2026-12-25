package keep

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Waiting for that step is no failure of the record.
func TestReadyCountsNoWaitAsAFailure(t *testing.T) {
	for _, waits := range []bool{true, false} {
		ctx, stop := context.WithCancel(t.Context())
		db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"vault": 25})))
		defer db.Close()
		if !waits {
			must(db.ExecContext(ctx, `DROP TABLE schema_migrations`))
		}
		m := &Mirror{Configured: func() map[string]string { return map[string]string{} }}
		m.seams = &mirrorSeams{timer: func(time.Duration) (<-chan time.Time, func() bool) {
			stop() // it has failed, and would try again
			return nil, func() bool { return true }
		}}
		m.Run(ctx, NewStore(db, nil), nil, nil)
		if got := m.Status(); got.Failing != 1 || (got.Failures == 0) != waits {
			t.Errorf("waits %v: %+v", waits, got)
		}
		stop()
	}
}

// While an upgrade has not come to a step that the Ready record reads, it waits for
// that step (ErrPending) and fails with nothing else.
func TestReadyWaitsForAnUpgrade(t *testing.T) {
	ctx := t.Context()
	ceilings := []map[string]int{{"vault": 25}}
	for n := 21; n <= versionStep; n++ {
		ceilings = append(ceilings, map[string]int{"keep": n})
	}
	for _, c := range ceilings {
		t.Run(fmt.Sprint(c), func(t *testing.T) {
			db := must(store.OpenMemory(store.WithMigrationCeiling(ctx, c)))
			defer db.Close()
			must(db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`))
			s := NewStore(db, nil)
			must(db.ExecContext(ctx, `INSERT INTO keep_titles(title_key,profile,created_at,updated_at) VALUES(?,'HD',1,1)`, core.MovieKey(1)))
			m := &Mirror{Configured: func() map[string]string { return map[string]string{} }}
			m.needFull.Store(true)
			if _, err := m.reload(ctx, s); err != nil && !errors.Is(err, ErrPending) || c["vault"] != 0 && err == nil {
				t.Error(err)
			}
		})
	}
}

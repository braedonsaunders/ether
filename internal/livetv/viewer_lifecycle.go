package livetv

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerTable("livetv", "livetv_policies", "user_id", store.ViewerMergeMove)
	// Catch-up watch state moves with the viewer; on a collision the target keeps its own.
	store.RegisterViewerTable("livetv", "livetv_catchup_watch", "user_id", store.ViewerMergeMove, "programme_id")
	// A viewer's own source and its channels name the viewer inside data.
	tables := []string{"livetv_sources", "livetv_channels"}
	store.RegisterViewerPurge("livetv", tables, purgeViewerSources)
	store.RegisterViewerMerge("livetv", tables, mergeViewerSources)
}

// viewerSourceIDs lists the viewer's own sources: one, or none.
func viewerSourceIDs(ctx context.Context, q store.Querier, d store.Dialect, viewerID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id FROM livetv_sources WHERE `+store.JSONInt(d, "data", "viewer")+`=? ORDER BY id`, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// lockViewerSources finds the viewer's sources and takes the locks a source
// change needs, in the order the rest of the package takes them.
func lockViewerSources(ctx context.Context, tx *sql.Tx, viewerID int64) (store.Dialect, []string, error) {
	d, err := store.ViewerTransactionDialect(ctx, tx)
	if err != nil {
		return d, nil, err
	}
	ids, err := viewerSourceIDs(ctx, tx, d, viewerID)
	if err != nil || len(ids) == 0 {
		return d, nil, err
	}
	if err := store.LockKey(ctx, d, tx, channelWriterLockKey); err != nil {
		return d, nil, err
	}
	for _, id := range ids {
		if err := store.LockKey(ctx, d, tx, sourceEditLockKey+id); err != nil {
			return d, nil, err
		}
	}
	return d, ids, nil
}

func purgeViewerSources(ctx context.Context, tx *sql.Tx, viewerID int64) error {
	d, ids, err := lockViewerSources(ctx, tx, viewerID)
	if err != nil || len(ids) == 0 {
		return err
	}
	for _, id := range ids {
		if err := removeSourceRows(ctx, tx, d, id); err != nil {
			return fmt.Errorf("remove the viewer's Live TV source: %w", err)
		}
	}
	return bumpImportedGuideEpoch(ctx, tx)
}

// mergeViewerSources hands the source to the viewer who stays. One viewer has
// one source, so a viewer who already has their own keeps that one and the
// other is removed.
func mergeViewerSources(ctx context.Context, tx *sql.Tx, fromID, intoID int64) error {
	d, ids, err := lockViewerSources(ctx, tx, fromID)
	if err != nil || len(ids) == 0 {
		return err
	}
	kept, err := viewerSourceIDs(ctx, tx, d, intoID)
	if err != nil {
		return err
	}
	if len(kept) > 0 {
		return purgeViewerSources(ctx, tx, fromID)
	}
	moved := `json_set(data,'$.viewer',?)`
	if d == store.Postgres {
		moved = `jsonb_set(data::jsonb,'{viewer}',to_jsonb(CAST(? AS BIGINT)))::text`
	}
	for _, table := range []string{"livetv_sources", "livetv_channels"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET data=`+moved+` WHERE `+store.JSONInt(d, "data", "viewer")+`=?`, intoID, fromID); err != nil {
			return fmt.Errorf("move the viewer's Live TV source: %w", err)
		}
	}
	return bumpImportedGuideEpoch(ctx, tx)
}

// FenceViewerSources keeps the sources of two viewers still while one is
// removed or merged into the other: a load that is running finishes first, so
// it cannot write the source back afterwards. release runs after the change.
func (s *Service) FenceViewerSources(ctx context.Context, fromID, intoID int64) (release func(committed bool), err error) {
	var held []func()
	undo := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	first, second := min(fromID, intoID), max(fromID, intoID)
	for _, id := range []int64{first, second} {
		if id <= 0 {
			continue
		}
		unlock, err := s.waitViewerSourceLock(ctx, id)
		if err != nil {
			undo()
			return nil, err
		}
		held = append(held, unlock)
	}
	ids, err := viewerSourceIDs(ctx, s.o.DB, store.DialectOf(s.o.DB), fromID)
	if err != nil {
		undo()
		return nil, err
	}
	for _, id := range ids {
		done, err := s.acquireRefreshWait(ctx, id, ownerEditLeaseWait)
		if err != nil {
			undo()
			return nil, err
		}
		held = append(held, done)
	}
	return func(committed bool) {
		undo()
		if committed && len(ids) > 0 {
			s.startGuideCleanup() // after the release: it needs the lease
		}
	}, nil
}

// waitViewerSourceLock is viewerSourceLock with a limit, like
// acquireRefreshWait: a save may be reading a slow provider.
func (s *Service) waitViewerSourceLock(ctx context.Context, viewerID int64) (func(), error) {
	mu := &s.viewerSourceState(viewerID).mu
	for deadline := time.Now().Add(ownerEditLeaseWait); !mu.TryLock(); {
		if !time.Now().Before(deadline) {
			return nil, errSourceBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return mu.Unlock, nil
}

// ViewerSourcesChanged follows a viewer who was removed, or merged into
// intoID, once that is saved: what this node keeps in memory is read again.
func (s *Service) ViewerSourcesChanged(ctx context.Context, fromID int64) {
	s.viewerSourceLocks.Delete(fromID)
	s.ExpireSourceCache()
	if !s.Enabled() {
		return
	}
	s.notifySourcesChanged()
	s.wakeSourceRefresh()
	if err := s.refreshVirtualGuideIfWarm(context.WithoutCancel(ctx)); err != nil && !errors.Is(err, context.Canceled) {
		s.o.Logger.Warn("Live TV lineup not reloaded after a viewer changed", "error", err)
	}
	s.bumpLineup()
}

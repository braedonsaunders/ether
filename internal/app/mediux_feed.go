package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediux"
	"github.com/braedonsaunders/ether/internal/store"
)

const mediuxFeedTask = "mediux-activity-feed"

func (a *App) runMediuxFeed(ctx context.Context) {
	m, _ := a.mediuxArtwork().(*ownerMediUX)
	if m == nil {
		return
	}
	ctx = store.MaintenanceWrite(ctx)
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(a.cfg.Read().Server.MachineIdentifier))
	offset := time.Duration(hash.Sum64()%1440) * time.Minute
	for ctx.Err() == nil {
		now := time.Now().UTC()
		slot := now.Truncate(24 * time.Hour).Add(offset)
		if !now.Before(slot) {
			work, cancel := context.WithTimeout(ctx, 15*time.Minute)
			err := m.feedPass(work, now)
			cancel()
			if err != nil && ctx.Err() == nil && !errors.Is(err, admin.ErrMediUXDisabled) {
				a.log.Warn("Mediux activity feed", "err", err)
			}
			slot = slot.Add(24 * time.Hour)
		}
		timer := time.NewTimer(time.Until(slot))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (m *ownerMediUX) feedPass(ctx context.Context, now time.Time) error {
	a := m.app
	if a.cfg.Read().MediUX.Disabled || a.artwork.OwnerEnabled != nil && !a.artwork.OwnerEnabled() {
		return nil
	}
	owner, err := a.users.Owner(ctx)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	targets, err := a.artwork.MediUXFeedTargets(ctx, owner.ID)
	if err != nil || len(targets) == 0 {
		return err
	}
	work, done, err := m.BeginRemote(ctx)
	if err != nil {
		return err
	}
	defer done()

	today := now.UTC().Truncate(24 * time.Hour)
	until := today.AddDate(0, 0, 1).Unix()
	var last int64
	// A shared row reserves at most one pass for this UTC date even if
	// leadership moves or the server restarts after a request. The next
	// day's pass can resume any finished dates the old leader did not save.
	err = a.db.QueryRowContext(work, `INSERT INTO maintenance_task(id,last_run,next_due,failure)
		VALUES(?,0,?,'') ON CONFLICT(id) DO UPDATE SET next_due=excluded.next_due
		WHERE maintenance_task.next_due<=? RETURNING last_run`, mediuxFeedTask, until, today.Unix()).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	start := today.AddDate(0, 0, -1)
	if last > 0 {
		start = maxTime(time.Unix(last, 0).UTC().AddDate(0, 0, 1), today.AddDate(0, 0, -13))
	}
	checked := make(map[mediux.Ref]error)
	var failures error
	for day := start; day.Before(today) && work.Err() == nil; day = day.AddDate(0, 0, 1) {
		refs, err := m.client.MediaFeed(work, day)
		if err == nil {
			for _, ref := range refs {
				if work.Err() != nil {
					break
				}
				apps := targets[ref]
				if len(apps) == 0 {
					continue
				}
				result, seen := checked[ref]
				if !seen {
					result = m.updateMediuxFeedSet(work, owner.ID, ref, apps)
					checked[ref] = result
				}
				err = errors.Join(err, result)
			}
		}
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", day.Format(time.DateOnly), err))
		} else if failures == nil {
			if _, err := a.db.ExecContext(work, `UPDATE maintenance_task SET last_run=?
				WHERE id=? AND next_due=? AND last_run<?`, day.Unix(), mediuxFeedTask, until, day.Unix()); err != nil {
				return err
			}
		}
	}
	if work.Err() != nil {
		return context.Cause(work)
	}
	return failures
}

func (m *ownerMediUX) updateMediuxFeedSet(ctx context.Context, owner int64, ref mediux.Ref, ids []string) error {
	apps := make([]artworkservice.MediUXApplication, 0, len(ids))
	var failures error
	for _, id := range ids {
		app, err := m.app.artwork.ReadMediUXApplication(ctx, owner, id)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			failures = errors.Join(failures, err)
		} else if app.FeedUpdates && app.FeedAvailable() {
			apps = append(apps, app)
		}
	}
	if len(apps) == 0 {
		return failures
	}
	set, err := m.client.Set(ctx, ref)
	if errors.Is(err, mediux.ErrNotFound) {
		return failures // a removed set does not remove the owner's saved artwork
	}
	if err != nil {
		return errors.Join(failures, err)
	}
	for _, app := range apps {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures = errors.Join(failures, m.applyMediuxFeedUpdate(ctx, owner, app, set))
	}
	return failures
}

func (m *ownerMediUX) applyMediuxFeedUpdate(ctx context.Context, owner int64, app artworkservice.MediUXApplication, set mediux.Set) error {
	if set.UpdatedAt.Before(app.Header.UpdatedAt) {
		return nil
	}
	assets, err := m.resolve(ctx, owner, app.Target, set)
	if err != nil {
		return err
	}
	selected, _ := mediuxSyncSelection(app, assets)
	if len(selected) == 0 {
		return nil
	}
	images, err := m.download(ctx, selected)
	if err != nil {
		return err
	}
	err = m.app.artwork.SyncMediUXFromFeed(ctx, owner, app.ID, set.Header, images)
	if errors.Is(err, artworkservice.ErrMediUXFeedInactive) || errors.Is(err, core.ErrNotFound) {
		return nil // restore or opt-out won after staging
	}
	return err
}

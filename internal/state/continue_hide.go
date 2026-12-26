package state

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("state_continue_hidden", 1, `CREATE TABLE state_continue_hidden(user_id INTEGER NOT NULL,item_key INTEGER NOT NULL,PRIMARY KEY(user_id,item_key));`)
	// hidden_at is when the viewer removed the title (unix ns; 0 for rows
	// removed before it was recorded), so a newer playback elsewhere can be
	// told from a stale one.
	store.Register("state_continue_hidden", 2, `ALTER TABLE state_continue_hidden ADD COLUMN hidden_at INTEGER NOT NULL DEFAULT 0;`)
	store.RegisterViewerTable("state", "state_continue_hidden", "user_id", store.ViewerMergeMove, "item_key")
	store.RegisterViewerRevision("state_continue_hidden", 3, "state_continue_hidden", "state_continue_hidden_revision", "")
}
func continueIdentity(ctx context.Context, db ancestryReader, key core.RatingKey) (core.RatingKey, error) {
	if key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason {
		show, _, err := childAncestry(ctx, db, key)
		if err != nil || show != 0 {
			return show, err
		}
	}
	return key, nil
}

// HideContinue removes a title from the viewer's Continue Watching and
// keeps its resume state. The removal of each in-progress movie or episode
// it covers is journaled for account sync in the same transaction.
func (s *State) HideContinue(ctx context.Context, uid int64, key core.RatingKey) error {
	_, err := s.hideContinue(ctx, uid, key, false, nil)
	return err
}

// DismissContinue is HideContinue for a card the viewer may have been looking
// at for a while. It reports false and removes nothing when the title, or
// another episode of its show, has been watched since the card was drawn. The
// check and the removal share one transaction, after accepted progress.
func (s *State) DismissContinue(ctx context.Context, uid int64, key core.RatingKey, card core.ContinueCard) (bool, error) {
	return s.hideContinue(ctx, uid, key, false, &card)
}

// HideContinueAccount is HideContinue for a removal read from the viewer's
// account: it is not journaled, so it is never sent back.
func (s *State) HideContinueAccount(ctx context.Context, uid int64, key core.RatingKey) error {
	_, err := s.hideContinue(ctx, uid, key, true, nil)
	return err
}

func (s *State) hideContinue(ctx context.Context, uid int64, key core.RatingKey, account bool, card *core.ContinueCard) (bool, error) {
	asked := s.now().UTC()
	identity, err := continueIdentity(ctx, s.db, key)
	if err != nil {
		return false, err
	}
	if s.pending != nil {
		// A return that is given at the same time comes before it or after it.
		done, err := s.pending.takeTurn(ctx, progressKey{uid, identity, watchRestore})
		if err != nil {
			return false, err
		}
		defer done()
	}
	// While this waits for the writer the viewer's other saves go on into the queue.
	// Those of the title that came before it are written first.
	var preceding []Event
	defer func() { s.publishWatchEvents(ctx, preceding, false) }()
	if err := s.lockWrites(ctx); err != nil {
		return false, err
	}
	defer s.unlockWrites()
	var returned *pendingWrite
	if preceding, returned, err = s.foldContinueLocked(ctx, uid, identity); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if card != nil {
		stale, err := continueCardStale(ctx, tx, uid, key, identity, *card)
		if err != nil || stale {
			return false, err
		}
	}
	// Watched again while this waited: then it is not the one that was removed.
	if again, err := continueCardStale(ctx, tx, uid, key, identity, core.ContinueCard{ProgressAt: asked}); err != nil || again {
		return false, err
	}
	cur, err := loadTx(ctx, tx, uid, key)
	if err != nil {
		return false, err
	}
	now := s.now().UTC()
	cur.ws.UpdatedAt = now
	if err := saveTx(ctx, tx, uid, cur); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state_continue_hidden(user_id,item_key,hidden_at) VALUES(?,?,?)
		ON CONFLICT(user_id,item_key) DO UPDATE SET hidden_at=excluded.hidden_at`, uid, identity, now.UnixNano()); err != nil {
		return false, err
	}
	if !account {
		evs, err := continueRemovals(ctx, tx, uid, identity, now)
		if err != nil {
			return false, err
		}
		if err := s.journalEvents(ctx, tx, evs, false); err != nil {
			return false, err
		}
	}
	if returned != nil {
		k := progressKey{uid, identity, watchRestore}
		settled, err := s.pending.settle(ctx, tx, []progressKey{k}, []pendingWrite{*returned})
		if err != nil {
			return false, err
		}
		err = tx.Commit()
		settled(err == nil)
		if err != nil {
			return false, err
		}
		s.pending.acknowledge(k, *returned)
	} else if err := tx.Commit(); err != nil {
		return false, err
	}
	s.gen.Add(1)
	return true, nil
}

// foldContinueLocked writes what waits of the title that a removal is about, an
// episode's under its show. A return into Continue Watching that waits is not written:
// the removal comes after it and takes its place.
func (s *State) foldContinueLocked(ctx context.Context, uid int64, identity core.RatingKey) (events []Event, returned *pendingWrite, err error) {
	if s.pending == nil {
		return nil, nil, nil
	}
	var keys []core.RatingKey
	for _, key := range s.pending.userKeys(uid) {
		of, err := continueIdentity(ctx, s.db, key)
		if err != nil {
			return nil, nil, err
		}
		if of == identity {
			keys = append(keys, key)
		}
	}
	if events, _, err = s.foldPendingWatchLocked(ctx, uid, keys); err != nil {
		return events, nil, err
	}
	s.pending.mu.Lock()
	defer s.pending.mu.Unlock()
	if w, ok := s.pending.entries[progressKey{uid, identity, watchRestore}]; ok {
		returned = &w
	}
	return events, returned, nil
}

// continueCardStale reports whether the viewer watched the card's title, or
// another episode of its show, after the card was drawn. An in-progress card
// carries the time of its resume point. A Next Up card has no time, but it
// always follows the show's latest viewing: it is stale once that viewing is
// unfinished or has reached the card's episode.
func continueCardStale(ctx context.Context, tx *sql.Tx, uid int64, key, identity core.RatingKey, card core.ContinueCard) (bool, error) {
	lo, hi := identity, identity+1
	if identity.Kind() == core.KindShow {
		lo, hi = 0, 0
		if !identity.Allocated() {
			lo, hi = core.EpisodeKey(identity.TMDB(), 0, 0), core.EpisodeKey(identity.TMDB()+1, 0, 0)
		}
	}
	var latest core.RatingKey
	var offset, viewed int64
	err := tx.QueryRowContext(ctx, `SELECT rating_key,view_offset_ns,last_viewed_at FROM (
		SELECT rating_key,view_offset_ns,last_viewed_at FROM state_watch
		WHERE user_id=? AND rating_key>=? AND rating_key<? AND last_viewed_at>0
		UNION ALL SELECT w.rating_key,w.view_offset_ns,w.last_viewed_at FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
		WHERE a.show_key=? AND a.kind=4 AND w.user_id=? AND w.last_viewed_at>0) AS viewings
		ORDER BY last_viewed_at DESC,rating_key DESC LIMIT 1`, uid, lo, hi, identity, uid).Scan(&latest, &offset, &viewed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !card.ProgressAt.IsZero() {
		// Clients carry the time in milliseconds.
		return unixTime(viewed).Truncate(time.Millisecond).After(card.ProgressAt), nil
	}
	if offset > 0 || latest == key {
		return true, nil
	}
	if key.Kind() != core.KindEpisode || latest.Kind() != core.KindEpisode {
		return false, nil
	}
	_, _, season, episode, err := store.ChildCoordinates(ctx, tx, key)
	if err != nil {
		return false, err
	}
	_, _, latestSeason, latestEpisode, err := store.ChildCoordinates(ctx, tx, latest)
	if err != nil {
		return false, err
	}
	return latestSeason > season || latestSeason == season && latestEpisode >= episode, nil
}

// continueRemovals lists the in-progress titles a removal covers: the movie
// itself, or every episode of the show with a resume point (one primary-key
// range of this viewer's rows).
func continueRemovals(ctx context.Context, tx *sql.Tx, uid int64, key core.RatingKey, at time.Time) ([]Event, error) {
	lo, hi := key, key+1
	switch key.Kind() {
	case core.KindMovie:
	case core.KindShow:
		lo, hi = 0, 0
		if !key.Allocated() {
			lo, hi = core.EpisodeKey(key.TMDB(), 0, 0), core.EpisodeKey(key.TMDB()+1, 0, 0)
		}
	default:
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT rating_key, view_offset_ns, duration_ns FROM state_watch
		WHERE user_id=? AND rating_key>=? AND rating_key<? AND view_offset_ns>0
 UNION ALL SELECT w.rating_key,w.view_offset_ns,w.duration_ns FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
 WHERE a.show_key=? AND a.kind=4 AND w.user_id=? AND w.view_offset_ns>0`, uid, lo, hi, key, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var evs []Event
	for rows.Next() {
		var k, off, dur int64
		if err := rows.Scan(&k, &off, &dur); err != nil {
			return nil, err
		}
		evs = append(evs, Event{Kind: EventContinueRemoved, UserID: uid, Key: core.RatingKey(k),
			Resume: time.Duration(off), Duration: time.Duration(dur), At: at})
	}
	return evs, rows.Err()
}

// RestoreContinue puts a title back that the viewer had removed. Every report of
// a player asks for it, so it writes only where there is something to put back.
func (s *State) RestoreContinue(ctx context.Context, uid int64, key core.RatingKey) error {
	_, hidden, err := s.ContinueHiddenAt(ctx, uid, key)
	if err != nil || !hidden {
		return err
	}
	identity, err := continueIdentity(ctx, s.db, key)
	if err != nil {
		return err
	}
	return s.writeOwn(ctx, progressKey{uid, identity, watchRestore}, pendingWrite{})
}

func restoreContinue(ctx context.Context, db interface {
	ancestryReader
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, uid int64, key core.RatingKey) error {
	identity, err := continueIdentity(ctx, db, key)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM state_continue_hidden WHERE user_id=? AND item_key=?`, uid, identity)
	return err
}

// ContinueHiddenAt reports whether the title is removed from the viewer's
// Continue Watching and when (zero when that was not recorded).
func (s *State) ContinueHiddenAt(ctx context.Context, uid int64, key core.RatingKey) (time.Time, bool, error) {
	identity, err := continueIdentity(ctx, s.db, key)
	if err != nil || s.restores(uid, identity, watchRestore) {
		return time.Time{}, false, err
	}
	var at int64
	err = s.db.QueryRowContext(ctx, `SELECT hidden_at FROM state_continue_hidden WHERE user_id=? AND item_key=?`, uid, identity).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return unixTime(at), true, nil
}

func (s *State) ContinueHidden(ctx context.Context, uid int64, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	if len(keys) == 0 {
		return out, nil
	}
	// Only allocated children need stored ancestry. Callers can already have
	// reduced episodes to their allocated show keys.
	var children []core.RatingKey
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if (key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason) && key.Allocated() && !seen[key] {
			children = append(children, key)
			seen[key] = true
		}
	}
	ancestry, err := s.allocatedAncestry(ctx, children)
	if err != nil {
		return nil, err
	}
	ids := make([]core.RatingKey, 0, len(keys))
	clear(seen)
	for _, key := range keys {
		if key.Kind() == core.KindEpisode || key.Kind() == core.KindSeason {
			if show := ancestry[key]; show != 0 {
				key = show
			} else if !key.Allocated() {
				key = core.ShowKey(key.TMDB())
			}
		}
		if !seen[key] {
			ids = append(ids, key)
			seen[key] = true
		}
	}
	// Asked before the rows are read: one that is written in between is in neither.
	restored := make(map[core.RatingKey]bool)
	for _, key := range ids {
		if s.restores(uid, key, watchRestore) {
			restored[key] = true
		}
	}
	dialect := store.DialectOf(s.db)
	source, arg := store.IntegerKeyRows(dialect, ids)
	query := `SELECT item_key FROM state_continue_hidden WHERE user_id=? AND item_key IN (` + source + `)`
	if dialect == store.SQLite {
		// The indexed viewer row gates expansion of the keys in the same read,
		// so a hide or restore is visible the next time this batch is read.
		query = store.SQLiteOnly + `SELECT hidden.item_key
			FROM (SELECT user_id FROM state_continue_hidden WHERE user_id=? LIMIT 1) AS viewer
			CROSS JOIN json_each(?) AS wanted
			CROSS JOIN state_continue_hidden AS hidden
			WHERE hidden.user_id=viewer.user_id AND hidden.item_key=wanted.value`
	}
	rows, err := s.db.QueryContext(ctx, query, uid, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if !restored[key] {
			out[key] = true
		}
	}
	return out, rows.Err()
}

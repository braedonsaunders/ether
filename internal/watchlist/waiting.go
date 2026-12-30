package watchlist

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What somebody puts on their watchlist or takes off counts at once, also while something
// else holds the database's only writer (core.WaitingLists). Every read of a viewer's list
// asks for what waits before it reads what is stored.

func waitingChanges(lists core.WaitingLists, viewerID int64) map[string]core.ListChange {
	if lists == nil {
		return nil
	}
	return lists.WaitingList(viewerID, core.WatchlistList)
}

func (s *Service) waiting(viewerID int64) map[string]core.ListChange {
	return waitingChanges(s.o.Waiting, viewerID)
}

// ChangesWait reports whether something the viewer has added or taken off is still to be
// stored. Then a count of what is stored isn't the length of their list.
func (s *Service) ChangesWait(viewerID int64) bool { return len(s.waiting(viewerID)) > 0 }

// storeWaiting has them stored, before what an account elsewhere says of the list is.
func (s *Service) storeWaiting(ctx context.Context, viewerID int64) error {
	if s.o.Waiting == nil {
		return nil
	}
	return s.o.Waiting.StoreWaiting(ctx, viewerID, core.WatchlistList)
}

func (s *Service) changeList(ctx context.Context, viewerID int64, change core.ListChange) error {
	if s.o.Waiting != nil {
		return s.o.Waiting.ChangeList(ctx, viewerID, core.WatchlistList, change)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.storeChange(ctx, tx, viewerID, change); err != nil {
		return err
	}
	return tx.Commit()
}

// storeChange is a change's part in the database, now or once the writer is free. Its note is
// the title as JSON, where it was looked up.
func (s *Service) storeChange(ctx context.Context, tx *sql.Tx, viewerID int64, change core.ListChange) error {
	key, err := core.ParseRatingKey(change.Subject)
	if err != nil {
		return nil // nothing that a list could hold
	}
	raw := change.Note
	_, canPush := s.o.Trakt.(traktWriter)
	var writesOn bool
	if canPush {
		if writesOn, err = s.traktWritesOn(ctx, tx); err != nil {
			return err
		}
	}
	if canPush && !writesOn {
		// Only a change that already waits is replaced while Trakt watchlists
		// are off: it would be sent, outdated, once they are on again.
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?)`,
			viewerID, key).Scan(&canPush); err != nil {
			return err
		}
	}
	var title *core.Title
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &title); err != nil {
			return err
		}
	} else if canPush && !change.On {
		if title, err = removalTitle(ctx, tx, viewerID, key); err != nil {
			return err
		}
		if title != nil {
			raw = mustTitle(*title)
		}
	}
	push := canPush && traktTitle(title)
	if push && !change.On {
		if push, err = traktRemovalWaits(ctx, tx, viewerID, key, s.o.Now()); err != nil {
			return err
		}
	}
	if change.On {
		_, err = storeAddAt(ctx, tx, viewerID, manualWrite, key, raw, change.At.Unix())
	} else {
		err = removeMembership(ctx, tx, viewerID, key)
	}
	if err != nil || !push {
		return err
	}
	if change.On {
		return s.queueTraktAdd(ctx, tx, viewerID, key, raw, writesOn)
	}
	_, err = queueTraktWrite(ctx, tx, viewerID, key, manualWrite, raw, false)
	return err
}

// queueTraktAdd has an add wait for the viewer's Trakt watchlist. pushChange sends it
// behind the answer, unless the list is known to be full: then it waits without asking
// Trakt. A removal is sent all the same, as a change that can clear the mark, and so is one
// add a day (traktFullAddDue), which finds out that the viewer made room on Trakt.
func (s *Service) queueTraktAdd(ctx context.Context, tx *sql.Tx, viewerID int64, key core.RatingKey, raw string, writesOn bool) error {
	// The add replaces or cancels a waiting removal, the only record that the title is on
	// Trakt.
	if err := recordOnTrakt(ctx, tx, viewerID, key, true); err != nil {
		return err
	}
	room, full, err := traktQueueRoom(ctx, tx, viewerID, key)
	if err != nil {
		return err
	}
	if !room {
		// The list is full and traktPendingMax adds already wait: this one stays in Ether
		// only, and a waiting removal of the title is cancelled, leaving it as it is on Trakt.
		s.o.Logger.Warn("watchlist Trakt list full and too many changes waiting, change kept in Ether only", "user", viewerID, "item", key)
		_, err := tx.ExecContext(ctx, `DELETE FROM watchlist_trakt_writes WHERE user_id=? AND item_key=?`, viewerID, key)
		return err
	}
	due := true
	if full && writesOn {
		if due, err = traktFullAddDue(ctx, tx, viewerID, s.o.Now()); err != nil {
			return err
		}
	}
	revision, err := queueTraktWrite(ctx, tx, viewerID, key, manualWrite, raw, true)
	if err != nil || due {
		return err
	}
	// It keeps its place among the waiting changes, which go out oldest attempt first.
	_, err = tx.ExecContext(ctx, `UPDATE watchlist_trakt_writes SET last_attempt=? WHERE user_id=? AND item_key=? AND revision=?`,
		s.o.Now().Unix(), viewerID, key, revision)
	return err
}

// waitingItems is what waits, for a list that has been read: the titles that are new at its
// beginning, the newest first, and the keys that don't stand where they are stored any more.
func (s *Service) waitingItems(ctx context.Context, viewerID int64, waiting map[string]core.ListChange, only core.RatingKey) (added []Item, gone map[core.RatingKey]bool, err error) {
	gone = make(map[core.RatingKey]bool, len(waiting))
	for subject, change := range waiting {
		key, err := core.ParseRatingKey(subject)
		if err != nil || only != 0 && key != only {
			continue
		}
		if !change.On {
			gone[key] = true
			continue
		}
		item := Item{AddedAt: time.Unix(change.At.Unix(), 0), Sources: []string{manualWrite}}
		if err := json.Unmarshal([]byte(change.Note), &item.Title); err != nil {
			return nil, nil, err
		}
		stored, err := s.storedSources(ctx, viewerID, key)
		if err != nil {
			return nil, nil, err
		}
		if slices.Contains(stored.Sources, manualWrite) {
			continue // it keeps its place
		}
		item.Sources = append(item.Sources, stored.Sources...)
		item.CheckedAt, item.AvailableAt = stored.CheckedAt, stored.AvailableAt
		gone[key] = true
		added = append(added, item)
	}
	slices.SortFunc(added, func(a, b Item) int {
		return cmp.Or(b.AddedAt.Compare(a.AddedAt), cmp.Compare(a.Title.Key, b.Title.Key))
	})
	return added, gone, nil
}

// storedSources is what is stored of one title: where it came from, and what is known of
// its availability.
func (s *Service) storedSources(ctx context.Context, viewerID int64, key core.RatingKey) (Item, error) {
	var item Item
	rows, err := s.db.QueryContext(ctx, `SELECT source,checked,available FROM watchlist_items WHERE user_id=? AND item_key=? ORDER BY added DESC,source`, viewerID, key)
	if err != nil {
		return item, err
	}
	defer rows.Close()
	for rows.Next() {
		var source string
		var checked, available int64
		if err := rows.Scan(&source, &checked, &available); err != nil {
			return item, err
		}
		item.Sources = append(item.Sources, source)
		item.seen(checked, available)
	}
	return item, rows.Err()
}

// seen adds what one source's row knows: the last check, and since when there is a stream.
func (i *Item) seen(checked, available int64) {
	if checked > 0 {
		if at := time.Unix(checked, 0); i.CheckedAt.IsZero() || at.After(i.CheckedAt) {
			i.CheckedAt = at
		}
	}
	if available > 0 {
		if at := time.Unix(available, 0); i.AvailableAt.IsZero() || at.Before(i.AvailableAt) {
			i.AvailableAt = at
		}
	}
}

// changedTitle is a title whose change has consequences once it is stored.
type changedTitle struct {
	viewer    int64
	key       core.RatingKey
	on, isNew bool
}

// maxChangedQueued bounds the consequences that wait. What is lost beyond it the next
// scheduled pass does.
const maxChangedQueued = 1024

// afterStored does what follows a change behind the answer: nobody waits for a check of the
// title or for Trakt.
func (s *Service) afterStored(change changedTitle) {
	select {
	case s.changed <- change:
	default:
	}
}

func (s *Service) runAfterStored(ctx context.Context) {
	push := make(chan changedTitle, maxChangedQueued)
	var pushing sync.WaitGroup
	defer pushing.Wait()
	pushing.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case change := <-push:
				s.pushChange(ctx, change)
			}
		}
	})
	for {
		select {
		case <-ctx.Done():
			return
		case change := <-s.changed:
			for s.waits(change) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(500 * time.Millisecond):
				}
			}
			if change.isNew {
				s.queueAdded(change.viewer, change.key)
			}
			if change.on && s.o.OnAdded != nil {
				s.o.OnAdded()
			}
			if s.o.OnChanged != nil {
				s.o.OnChanged(change.viewer)
			}
			select {
			case push <- change:
			default:
			}
		}
	}
}

func (s *Service) waits(change changedTitle) bool {
	_, waits := s.waiting(change.viewer)[change.key.String()]
	return waits
}

// pushChange tells Trakt about one title. What fails is tried again by the scheduled pass.
func (s *Service) pushChange(ctx context.Context, change changedTitle) {
	writer, ok := s.o.Trakt.(traktWriter)
	if !ok {
		return
	}
	var revision string
	err := s.db.QueryRowContext(ctx, `SELECT revision FROM watchlist_trakt_writes WHERE user_id=? AND item_key=? AND last_attempt=0`, change.viewer, change.key).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil {
		_, _, err = s.deliverTraktWrite(ctx, writer, change.viewer, change.key, revision)
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, errTraktWritesOff) {
		s.o.Logger.Warn("watchlist Trakt write pending", "user", change.viewer, "item", change.key, "err", err)
	}
}

// traktBehind reports a viewer for whom Trakt has refused a change that is still to be made.
// Writes whose automatic resend already stopped for not_found are not still to be made.
// Its caller (Mutate) only reports TraktPending, so erring on behind is safe: it has the
// client show that Ether will try Trakt again.
func (s *Service) traktBehind(ctx context.Context, viewerID int64) bool {
	rows, err := s.db.QueryContext(ctx, `SELECT item_key,revision,title FROM watchlist_trakt_writes
		WHERE user_id=? AND source=? AND last_attempt>0 AND lease=''`, viewerID, manualWrite)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var revision, title string
		if err := rows.Scan(&key, &revision, &title); err != nil {
			// Rows matched and the read broke off: writes not seen may still wait.
			return true
		}
		id := traktWriteID{userID: viewerID, key: key, revision: revision}
		if !s.traktNotFoundStopped(id, title) {
			return true
		}
	}
	// A read that breaks off halfway only saw some of the rows: report behind,
	// because nothing shows the writes after that row all stopped.
	return rows.Err() != nil
}

// exportedKeys puts what waits on the stored keys of a list.
func exportedKeys(waiting map[string]core.ListChange, stored []core.RatingKey) []core.RatingKey {
	if len(waiting) == 0 {
		return stored
	}
	keys := slices.DeleteFunc(stored, func(key core.RatingKey) bool {
		_, waits := waiting[key.String()]
		return waits
	})
	for subject, change := range waiting {
		if key, err := core.ParseRatingKey(subject); err == nil && change.On {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

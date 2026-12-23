package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ListChoice is what a person chooses when a list is switched on.
type ListChoice struct {
	Source string
	// Shows is how much of each show is kept; nil is all of it and what is still
	// to come, as a press on a show asks for. It counts for shows nobody keeps yet.
	Shows *Policy
	// First keeps only so many of the first titles; 0 is the whole list.
	First int
}

// SwitchOnList has a list keep what is on it now and what is added later, or
// changes what was chosen for one that does. Whoever switches it on confirms all
// of it: its titles are not asked for one by one. One that was off before begins
// anew, except that what was stopped by hand stays so.
//
// Before anything calls this, Lists.SeasonsInLine has to be connected: without it
// the shows of a long list are all taken in as soon as each was looked at once.
func (s Service) SwitchOnList(ctx context.Context, p Principal, c ListChoice) (l List, err error) {
	if !p.allows("sources.manage") {
		return List{}, ErrForbidden
	}
	if c.Source == "" || c.First < 0 {
		return List{}, errors.New("keep: a list needs a source, and a number that is not negative")
	}
	shows := Policy{All: true, Future: true}
	if c.Shows != nil {
		shows = *c.Shows
	}
	policy, err := json.Marshal(ShowPolicy{Policy: shows, Feeds: true, Auto: true})
	if err != nil {
		return List{}, err
	}
	err = s.changeLists(ctx, p, func(st *Store) error {
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		l, err = scanList(st.db.QueryRowContext(ctx, `INSERT INTO keep_lists(source,by_id,policy,most,look_at,created_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(source) DO UPDATE SET by_id=CASE WHEN keep_lists.enabled=1 THEN keep_lists.by_id ELSE excluded.by_id END,
 complete_at=CASE WHEN keep_lists.enabled=1 THEN keep_lists.complete_at ELSE 0 END,had=CASE WHEN keep_lists.enabled=1 THEN keep_lists.had ELSE 0 END,
 enabled=1,policy=excluded.policy,most=excluded.most,look_at=excluded.look_at,revision=keep_lists.revision+1 RETURNING `+listColumns,
			c.Source, p.ID, string(policy), c.First, ms(at), ms(at)))
		return err
	})
	return l, err
}

// SwitchOffList ends a list. What it brought and nothing holds yet is not kept any
// more, unless somebody else does; what is held stays (LetGoOfLeft). A list that
// is off already changes nothing.
func (s Service) SwitchOffList(ctx context.Context, p Principal, id int64) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		if l, err := st.lockList(ctx, id); err != nil || !l.On {
			return err
		}
		off := func(state ListState) ListState {
			next, _ := nextListed(listFacts{state: state, whole: true})
			return next
		}
		for _, state := range []ListState{ListWaiting, ListAsking, ListKept} {
			var err error
			if next := off(state); next == "" {
				_, err = st.db.ExecContext(ctx, `DELETE FROM keep_list_titles WHERE list_id=? AND state=?`, id, state)
			} else {
				_, err = st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state=?`, next, id, state)
			}
			if err != nil {
				return err
			}
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=0,look_at=NULL,revision=revision+1 WHERE id=?`, id))
	})
}

// AnswerList answers for all titles of a list that wait for a yes because it grew
// suddenly: with yes they get their turn, with no they are stopped. revision is
// the list's as it was shown; if more have come to wait since, it is ErrStale.
func (s Service) AnswerList(ctx context.Context, p Principal, id, revision int64, yes bool) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	next := ListStopped
	if yes {
		next = ListWaiting
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		l, err := st.lockList(ctx, id)
		if err != nil {
			return err
		}
		if l.Revision != revision {
			return ErrStale
		}
		_, err = st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0,fresh=0 WHERE list_id=? AND state=?`, next, id, ListAsking)
		return err
	})
}

// LetGoOfLeft ends the list's part in the titles it does not have any more and that
// stayed because something of them is held, and returns how many. Nothing is
// deleted from an account. It goes through them one by one: called again after a
// failure it goes on.
func (s Service) LetGoOfLeft(ctx context.Context, p Principal, id int64) (n int, err error) {
	if !p.allows("sources.manage") {
		return 0, ErrForbidden
	}
	var keys []core.RatingKey
	if err := s.Store.listsReady(ctx); err != nil {
		return 0, err
	}
	if err := s.Store.each(ctx, `SELECT title_key FROM keep_list_titles WHERE list_id=? AND state=? ORDER BY title_key`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		keys = append(keys, key)
		return err
	}, id, ListLeft); err != nil {
		return 0, err
	}
	for _, key := range keys {
		err := s.changeLists(ctx, p, func(st *Store) error {
			l, err := st.lockList(ctx, id)
			if err != nil {
				return err
			}
			var left bool
			if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_list_titles WHERE list_id=? AND title_key=? AND state=?)`, id, key, ListLeft).Scan(&left); err != nil || !left {
				return err // the list has it again
			}
			if k, err := st.Find(ctx, key, scopeOf(key), AutoSlot); err == nil {
				if _, _, err := st.removeReason(ctx, k.ID, l.reason()); err != nil {
					return err
				}
				n++
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			return st.writeListed(ctx, id, nil, []core.RatingKey{key})
		})
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// Stop ends for a film, an episode or a show what p, lists and requests want of
// it, and reports whether another person or a show still keeps it. No list that
// has it now brings it back, only a person's press does. What a list has of it but
// nothing keeps yet is stopped too. ErrNotFound when there was nothing to stop.
// Nothing is deleted from an account.
func (s Service) Stop(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	err = s.changeLists(ctx, p, func(st *Store) error {
		// The lists before the title (locks.go).
		if _, err := st.readIDs(ctx, `SELECT id FROM keep_lists ORDER BY id`+store.ForUpdate(store.DialectOf(st.pool))); err != nil {
			return err
		}
		k, err := st.Find(ctx, key, scopeOf(key), AutoSlot)
		if err == nil {
			k, err = scanKeep(st.db.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE id=? RETURNING `+keepColumns, k.ID))
		}
		ended := false
		if err == nil {
			reasons, err := st.Reasons(ctx, k.ID)
			if err != nil {
				return err
			}
			for _, r := range reasons {
				if r != p.reason() && r.Reason != ReasonList && r.Reason != ReasonRequest {
					stillKept = true
					continue
				}
				if _, _, err := st.removeReason(ctx, k.ID, r); err != nil {
					return err
				}
				ended = true
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		n, err := changedRows(st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE title_key=? AND state<>?`, ListStopped, key, ListStopped))
		if err == nil && n == 0 && !ended {
			err = ErrNotFound
		}
		return err
	})
	return stillKept && err == nil, err
}

// LookAtList has a list read as soon as may be: something changed at its source.
// For one that is off, or that nobody switched on, it does nothing.
func (s *Store) LookAtList(ctx context.Context, source string) error {
	if err := s.listsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			return nil
		}
		return err
	}
	asked := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE source=? AND enabled=1`, ms(at), source))
		if asked = err == nil && n > 0; !asked {
			return err
		}
		return s.notify(ctx, tx)
	})
	if asked && err == nil {
		s.wake(ctx)
	}
	return err
}

// Lists are the lists that were ever switched on, with how far each one is.
func (s Service) Lists(ctx context.Context, p Principal) (out []List, err error) {
	if !p.allows("sources.view") {
		return nil, ErrForbidden
	}
	if err := s.Store.listsReady(ctx); err != nil {
		return nil, err
	}
	err = s.Store.snapshot(ctx, func(st *Store) error {
		lists := map[int64]List{}
		if err := st.each(ctx, `SELECT `+listColumns+` FROM keep_lists`, func(rows *sql.Rows) error {
			l, err := scanList(rows)
			l.Titles = map[ListState]int{}
			lists[l.ID] = l
			return err
		}); err != nil {
			return err
		}
		if err := st.each(ctx, `SELECT list_id,state,COUNT(*) FROM keep_list_titles GROUP BY list_id,state`, func(rows *sql.Rows) error {
			var id int64
			var state ListState
			var n int
			err := rows.Scan(&id, &state, &n)
			if l, ok := lists[id]; ok {
				l.Titles[state] = n
			}
			return err
		}); err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(lists)) {
			out = append(out, lists[id])
		}
		return nil
	})
	return out, err
}

// changeLists runs a person's change of lists in one transaction, tells of it
// under their name and wakes the leader.
func (s Service) changeLists(ctx context.Context, p Principal, change func(*Store) error) error {
	if err := s.Store.listsReady(ctx); err != nil {
		return err
	}
	err := s.Store.tx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		st.by, st.quiet = p.ID, true // one change, told of below
		if err := change(st); err != nil {
			return err
		}
		st.tellList()
		return s.Store.notify(ctx, tx)
	})
	if err != nil {
		return fmt.Errorf("keep: change lists: %w", err)
	}
	s.Store.wake(ctx)
	return nil
}

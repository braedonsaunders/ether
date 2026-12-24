package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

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
// changes what was chosen for one that does. Whoever switches it on confirms all that
// is on it, and whoever asks for more of its titles those it had: they are not asked
// for one by one. What was stopped by hand stays so.
//
// Whoever calls this refuses it while an older server is there (Lists.Known).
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
		n, err := changedRows(st.db.ExecContext(ctx, `INSERT INTO keep_lists(source,by_id,policy,most,look_at,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(source) DO NOTHING`, c.Source, p.ID, string(policy), c.First, ms(at), ms(at)))
		if err != nil {
			return err
		}
		var id int64
		if err := st.db.QueryRowContext(ctx, `SELECT id FROM keep_lists WHERE source=?`, c.Source).Scan(&id); err != nil {
			return err
		}
		if l, err = st.lockList(ctx, id); err != nil || n > 0 {
			return err
		}
		again := !l.On
		if again {
			// What was leaving and is not seen to yet has not left: readings say whether
			// it does. They begin anew, as for a list that was never read.
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state=?`, ListKept, id, ListLeaving); err != nil {
				return err
			}
			l.By, l.stamp, l.SettledAt, l.Had = p.ID, nil, time.Time{}, 0
		}
		if again || l.First != c.First {
			// Which of them count is another question now, for the next reading.
			// They are known, and so no growth.
			if _, err := st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state IN (?,?)`, ListBeyond, id, ListWaiting, ListAsking); err != nil {
				return err
			}
		}
		stamp, err := json.Marshal(l.stamp)
		if err != nil {
			return err
		}
		if err := changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=1,by_id=?,policy=?,most=?,stamp=?,settled_at=?,had=?,look_at=?,rest_until=0,trouble='',revision=revision+1 WHERE id=?`,
			l.By, string(policy), c.First, string(stamp), ms(l.SettledAt), l.Had, ms(at), id)); err != nil {
			return err
		}
		l, err = st.lockList(ctx, id)
		return err
	})
	return l, err
}

// SwitchOffList ends a list. The leader sees to its titles one by one, before it
// begins anything else for a list (listLeaves): what nothing holds is not kept any
// more, unless somebody else wants it; what is held stays (LetGoOfLeft). A list that
// is off already changes nothing.
func (s Service) SwitchOffList(ctx context.Context, p Principal, id int64) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		l, err := st.lockList(ctx, id)
		if err != nil || !l.On {
			return err
		}
		l.On = false
		if _, err := st.sortList(ctx, l, ListReading{}, time.Time{}); err != nil {
			return err
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET enabled=0,look_at=NULL,rest_until=0,trouble='',revision=revision+1 WHERE id=?`, id))
	})
}

// AnswerList answers for all titles of a list that wait for a yes because it grew
// suddenly: with yes they are as any other title of it, and the next reading, which
// comes at once, says which of them count; with no they are stopped.
// revision is the list's as it was shown; if more have come to wait since, it is
// ErrStale.
func (s Service) AnswerList(ctx context.Context, p Principal, id, revision int64, yes bool) error {
	if !p.allows("sources.manage") {
		return ErrForbidden
	}
	return s.changeLists(ctx, p, func(st *Store) error {
		l, err := st.lockList(ctx, id)
		if err != nil {
			return err
		}
		if l.Revision != revision {
			return ErrStale
		}
		next := ListStopped
		if yes {
			next = ListBeyond
		}
		if _, err := st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND state=?`, next, id, ListAsking); err != nil {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		return changed(st.db.ExecContext(ctx, `UPDATE keep_lists SET look_at=CASE WHEN enabled=1 THEN CAST(? AS BIGINT) END,revision=revision+1 WHERE id=?`, ms(at), id))
	})
}

// LetGoOfLeft ends the list's part in the titles it wants no more and that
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
			t := titleOnList{key: key}
			if err := st.db.QueryRowContext(ctx, `SELECT place,on_list FROM keep_list_titles WHERE list_id=? AND title_key=? AND state=?`, id, key, ListLeft).Scan(&t.place, &t.on); errors.Is(err, sql.ErrNoRows) {
				return nil // the list wants it again
			} else if err != nil {
				return err
			}
			if k, err := st.Find(ctx, key, scopeOf(key), AutoSlot); err == nil {
				if _, _, err := st.removeReason(ctx, k.ID, l.left()); err != nil {
					return err
				}
				n++
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
			if t.state = ListBeyond; !t.on {
				return st.writeListed(ctx, id, nil, []core.RatingKey{key})
			}
			return st.writeListed(ctx, id, []titleOnList{t}, nil)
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
	// Whoever writes what a list says of a title holds the list. One that came to
	// have this one meanwhile is locked in another try.
	for range 3 {
		if stillKept, err = s.stop(ctx, p, key); !errors.Is(err, errListMoved) {
			break
		}
	}
	return stillKept, err
}

func (s Service) stop(ctx context.Context, p Principal, key core.RatingKey) (stillKept bool, err error) {
	err = s.changeLists(ctx, p, func(st *Store) error {
		// The lists before the title (locks.go).
		lists, err := st.readIDs(ctx, `SELECT id FROM keep_lists WHERE id IN (SELECT list_id FROM keep_list_titles WHERE title_key=?) ORDER BY id`+store.ForUpdate(store.DialectOf(st.pool)), key)
		if err != nil {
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
				if r != p.reason() && !r.ofList() && r.Reason != ReasonRequest {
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
		for _, id := range lists {
			n, err := changedRows(st.db.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND title_key=? AND state<>?`, ListStopped, id, key, ListStopped))
			if err != nil {
				return err
			}
			ended = ended || n > 0
		}
		var more bool
		if err := st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_list_titles WHERE title_key=? AND state<>?)`, key, ListStopped).Scan(&more); err != nil {
			return err
		}
		switch {
		case more:
			return errListMoved
		case !ended:
			return ErrNotFound
		}
		return nil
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
	// Every build and every sync comes by here, and hardly any has a list: only then
	// is something written.
	asked := false
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_lists WHERE source=? AND enabled=1)`, source).Scan(&asked); err != nil || !asked {
		return err
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// Another time than before in any case: a reading that is under way began
		// before this and puts off only the time it began by.
		n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_lists SET look_at=CASE WHEN look_at<=? THEN look_at-1 ELSE CAST(? AS BIGINT) END WHERE source=? AND enabled=1`, ms(at), ms(at), source))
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

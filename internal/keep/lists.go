package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A list (a watchlist, a collection from outside) that is switched on keeps
// what is on it: it is one more reason of ordinary keeps. keep_lists has the
// lists, keep_list_titles what each one has and what became of it (ListState).
const (
	listStep     = 50
	listRankStep = 51
	// listLookEvery is how often a list is read when nothing tells of a change
	// (LookAtList). It is a reading of what Ether has stored.
	listLookEvery = time.Hour
)

func init() {
	// A list's row stays when it is switched off (enabled): what was stopped by
	// hand and what is still held are told by its titles. source is who can read
	// it, in the reader's own words; by_id who switched it on; policy how much of
	// a show it keeps; most how many of its first titles count, 0 for all.
	// complete_at is when it was last read whole and had how many titles it had
	// then, both 0 before the first time. revision moves when a person or a
	// reading changes it.
	//
	// Of a title: place is where it was on the list while it waited; fresh that it was not
	// there when the list was last read whole; after_at until when it is put off.
	//
	// A job's rank is 0 when a person wants its title, 1 when only lists do
	// (rankSQL): people come first. Its index has a step of its own, so that it is
	// built while the server runs.
	store.Register("keep", listStep, `
CREATE TABLE keep_lists(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 source TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL DEFAULT 1,
 by_id INTEGER NOT NULL DEFAULT 0,
 policy TEXT NOT NULL,
 most INTEGER NOT NULL DEFAULT 0,
 complete_at BIGINT NOT NULL DEFAULT 0,
 had INTEGER NOT NULL DEFAULT 0,
 look_at BIGINT,
 revision INTEGER NOT NULL DEFAULT 1,
 created_at BIGINT NOT NULL
);
CREATE TABLE keep_list_titles(
 list_id INTEGER NOT NULL REFERENCES keep_lists(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 place INTEGER NOT NULL,
 state TEXT NOT NULL,
 fresh INTEGER NOT NULL DEFAULT 1,
 after_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(list_id,title_key)
);
CREATE INDEX keep_list_titles_key ON keep_list_titles(title_key);
CREATE INDEX keep_list_titles_state ON keep_list_titles(list_id,state,title_key);
CREATE INDEX keep_list_titles_waiting ON keep_list_titles(place,list_id) WHERE state='waiting';
CREATE INDEX keep_list_titles_leaving ON keep_list_titles(list_id,title_key) WHERE state='leaving';
CREATE INDEX keep_list_titles_after ON keep_list_titles(after_at) WHERE after_at>0;
ALTER TABLE keep_jobs ADD COLUMN rank INTEGER NOT NULL DEFAULT 0;
`+historyListColumns)
	store.Register("keep", listRankStep, `
CREATE INDEX keep_jobs_rank ON keep_jobs(rank,due_at,id) WHERE due_at IS NOT NULL;
`)
}

// List is a list that keeps titles.
type List struct {
	ID     int64
	Source string // whose it is and which, in the words of its reader
	On     bool
	By     int64  // who switched it on, whose profile its titles get
	Shows  Policy // how much of a show it keeps; a show that is kept already stays as it is
	First  int    // only so many of its first titles; 0 for all
	// CompleteAt is when it was last read whole, zero before the first time, and
	// Had how many titles it had then.
	CompleteAt time.Time
	Had        int
	Revision   int64
	CreatedAt  time.Time
	// Titles counts its titles by what became of them.
	Titles map[ListState]int
}

// ListReading is what a list has: its films and shows in its order. Complete is
// false when something can be missing: a source that did not answer, one that
// gives only a part, titles that nobody could tell yet.
type ListReading struct {
	Titles   []core.RatingKey
	Complete bool
}

const listColumns = `id,source,enabled,by_id,policy,most,complete_at,had,revision,created_at`

func scanList(row interface{ Scan(...any) error }) (List, error) {
	var l List
	var on, complete, created int64
	var policy string
	err := row.Scan(&l.ID, &l.Source, &on, &l.By, &policy, &l.First, &complete, &l.Had, &l.Revision, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return List{}, ErrNotFound
	}
	if err != nil {
		return List{}, err
	}
	var shows ShowPolicy
	if err := json.Unmarshal([]byte(policy), &shows); err != nil {
		return List{}, fmt.Errorf("keep: list %d: %w", l.ID, err)
	}
	l.On, l.Shows, l.CompleteAt, l.CreatedAt = on != 0, shows.Policy, fromMS(complete), fromMS(created)
	return l, nil
}

// reason is why the list's titles are kept.
func (l List) reason() Reason {
	return Reason{Reason: ReasonList, Source: strconv.FormatInt(l.ID, 10)}
}

// listsReady is nil once lists can keep titles.
func (s *Store) listsReady(ctx context.Context) error {
	ok, err := s.applied(ctx, "keep", renumberStep, everHeldStep, showReasonsStep, showPassStep, listStep, listRankStep)
	if err == nil && !ok {
		err = ErrPending
	}
	return err
}

// lockList locks a list. It comes before every title: whoever changes what
// became of a list's title holds its list (locks.go).
func (s *Store) lockList(ctx context.Context, id int64) (List, error) {
	return scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE id=?`+store.ForUpdate(store.DialectOf(s.pool)), id))
}

// liveSQL is whether the reason w of a title t wants it: not one of a list that
// does not have it any more.
const liveSQL = `NOT (w.reason='` + ReasonList + `' AND EXISTS(SELECT 1 FROM keep_list_titles l
 WHERE l.list_id=CASE WHEN w.reason='` + ReasonList + `' THEN CAST(w.source AS BIGINT) END AND l.title_key=t.title_key AND l.state='` + string(ListLeft) + `'))`

// leftByLists are those of ids that nothing keeps but lists that do not have them
// any more. Such a title is kept in every way that protects it, and nothing is
// done for it: no search, no add, no copy in the place of one that is lost.
func (s *Store) leftByLists(ctx context.Context, ids []int64) (left []int64, err error) {
	if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
		return nil, err
	}
	for part := range slices.Chunk(ids, membersPage) {
		of, err := s.readIDs(ctx, `SELECT t.id FROM keep_titles t WHERE t.id IN (`+marks(len(part))+`) AND EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=t.id AND w.reason='`+ReasonList+`')
 AND NOT EXISTS(SELECT 1 FROM keep_reasons w WHERE w.keep_id=t.id AND `+liveSQL+`) ORDER BY t.id`, anys(part)...)
		if err != nil {
			return nil, err
		}
		left = append(left, of...)
	}
	return left, nil
}

// titleOnList is a title of a list as it is stored.
type titleOnList struct {
	key   core.RatingKey
	place int
	state ListState
	fresh bool
}

// ReadList makes what a reading says the list's, in one transaction of the leader,
// and reports whether anything of it changed. It writes only rows that differ, and
// the place of a title only while that waits: it is the order they are kept in.
// The keeps follow one by one (Lists); only a show that is back is looked at again
// from here.
func (s *Store) ReadList(ctx context.Context, id int64, in ListReading) (changes bool, err error) {
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		l, err := st.lockList(ctx, id)
		if err != nil {
			return err
		}
		if !l.On {
			return nil
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		rows := map[core.RatingKey]titleOnList{}
		if err := st.each(ctx, `SELECT title_key,place,state,fresh FROM keep_list_titles WHERE list_id=?`, func(r *sql.Rows) error {
			var t titleOnList
			err := r.Scan(&t.key, &t.place, &t.state, &t.fresh)
			rows[t.key] = t
			return err
		}, id); err != nil {
			return err
		}
		titles := l.counts(in.Titles)
		places, anew := make(map[core.RatingKey]int, len(titles)), 0
		for i, key := range titles {
			places[key] = i
			if t, had := rows[key]; !had || t.fresh {
				anew++
			}
		}
		grew := grewSuddenly(!l.CompleteAt.IsZero(), l.Had, anew)
		for _, key := range titles {
			if _, had := rows[key]; !had {
				rows[key] = titleOnList{key: key, fresh: true}
			}
		}
		var write []titleOnList
		var gone, back []core.RatingKey
		asks := false
		for _, key := range slices.Sorted(maps.Keys(rows)) {
			t := rows[key]
			place, on := places[key]
			state, move := nextListed(listFacts{state: t.state, on: on, whole: in.Complete, asks: grew && t.fresh})
			next := titleOnList{key: key, place: t.place, state: state, fresh: t.fresh && !in.Complete}
			if on && (state == ListWaiting || state == ListAsking) {
				next.place = place
			}
			switch {
			case state == "":
				gone = append(gone, key)
			case next != t:
				write = append(write, next)
			}
			asks = asks || state == ListAsking && t.state != ListAsking
			if move == listResume {
				back = append(back, key)
			}
		}
		if err := st.listBack(ctx, l, back); err != nil {
			return err
		}
		if err := st.writeListed(ctx, id, write, gone); err != nil {
			return err
		}
		set, args := `look_at=?`, []any{ms(at.Add(listLookEvery))}
		if in.Complete {
			set, args = set+`,complete_at=?,had=?`, append(args, ms(at), len(titles))
		}
		if asks { // what a person is asked is another question now
			set += `,revision=revision+1`
		}
		if changes = len(write)+len(gone) > 0; changes {
			st.tellList()
		}
		return changed(tx.ExecContext(ctx, `UPDATE keep_lists SET `+set+` WHERE id=?`, append(args, id)...))
	})
	return changes && err == nil, err
}

// counts are the titles of a reading that count: films and shows, each at its
// first place, and only the first ones if a person chose that.
func (l List) counts(titles []core.RatingKey) []core.RatingKey {
	out, there := make([]core.RatingKey, 0, len(titles)), map[core.RatingKey]bool{}
	for _, key := range titles {
		if kind := key.Kind(); kind != core.KindMovie && kind != core.KindShow || there[key] {
			continue
		}
		if l.First > 0 && len(out) == l.First {
			break
		}
		there[key] = true
		out = append(out, key)
	}
	return out
}

// writeListed writes rows of a list's titles and deletes others.
func (s *Store) writeListed(ctx context.Context, list int64, rows []titleOnList, gone []core.RatingKey) error {
	for part := range slices.Chunk(rows, membersPage) {
		args := make([]any, 0, 5*len(part))
		for _, t := range part {
			args = append(args, list, t.key, t.place, t.state, store.BoolInt(t.fresh))
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_list_titles(list_id,title_key,place,state,fresh) VALUES `+values(len(part), 5)+`
 ON CONFLICT(list_id,title_key) DO UPDATE SET place=excluded.place,state=excluded.state,fresh=excluded.fresh`, args...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(gone, membersPage) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_list_titles WHERE list_id=? AND title_key IN (`+marks(len(part))+`)`, append([]any{list}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// listBack has the shows among keys looked at again, which the list has again
// after they had left it, and tells of all of them.
func (s *Store) listBack(ctx context.Context, l List, keys []core.RatingKey) error {
	if len(keys) == 0 {
		return nil
	}
	var shows []int64
	for part := range slices.Chunk(keys, membersPage) {
		of, err := s.readIDs(ctx, `SELECT id FROM keep_titles WHERE scope='show' AND slot=? AND title_key IN (`+marks(len(part))+`)`, append([]any{AutoSlot}, anys(part)...)...)
		if err != nil {
			return err
		}
		shows = append(shows, of...)
	}
	slices.Sort(shows)
	for _, id := range shows {
		if err := s.showChanged(ctx, id); err != nil && !errors.Is(err, ErrStale) { // it ended just now
			return err
		}
	}
	return s.tellListed(ctx, l, EventListBack, keys...)
}

// tellListed tells in the history of what a list does with titles.
func (s *Store) tellListed(ctx context.Context, l List, event string, keys ...core.RatingKey) error {
	events := make([]HistoryEvent, len(keys))
	for i, key := range keys {
		events[i] = HistoryEvent{Title: key, Event: event, Actor: s.by, List: l.ID, ApprovedBy: l.By}
	}
	return s.recordNow(ctx, events...)
}

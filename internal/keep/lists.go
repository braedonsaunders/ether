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
	// then, both 0 while all that is on it is one import. revision is the version
	// of the list: a person's choice raises it, and so do titles that begin to wait
	// for a yes. Nothing that began at another one is written. trouble is why it does
	// not go on (ListTrouble), rest_until until when none of its titles is kept.
	//
	// Of a title: place is where it was on the list while it waited; on_list that
	// the last reading that says so had it; after_at until when it is put off.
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
 rest_until BIGINT NOT NULL DEFAULT 0,
 trouble TEXT NOT NULL DEFAULT '',
 revision INTEGER NOT NULL DEFAULT 1,
 created_at BIGINT NOT NULL
);
CREATE TABLE keep_list_titles(
 list_id INTEGER NOT NULL REFERENCES keep_lists(id) ON DELETE CASCADE,
 title_key INTEGER NOT NULL,
 place INTEGER NOT NULL,
 state TEXT NOT NULL,
 on_list INTEGER NOT NULL DEFAULT 1,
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

// ListTrouble is why a list does not go on by itself just now.
type ListTrouble string

const (
	ListFine      ListTrouble = ""
	ListUnread    ListTrouble = "unread"     // its source could not be read
	ListEmpty     ListTrouble = "empty"      // it had titles, and says now that it has none: not believed
	ListNoProfile ListTrouble = "no-profile" // there is no profile to keep its titles with
)

// List is a list that keeps titles.
type List struct {
	ID     int64
	Source string // whose it is and which, in the words of its reader
	On     bool
	By     int64  // who switched it on, whose profile its titles get
	Shows  Policy // how much of a show it keeps; a show somebody wants already stays as it is
	First  int    // only so many of its first titles; 0 for all
	// CompleteAt is when it was last read whole, and Had how many titles it had
	// then. Both are zero until that has happened since it was switched on, or since
	// more of its titles were asked for.
	CompleteAt time.Time
	Had        int
	Trouble    ListTrouble
	Revision   int64
	CreatedAt  time.Time
	// Titles counts its titles by what became of them.
	Titles map[ListState]int

	lookAt int64 // when it was to be read, as it was stored
}

// ListReading is what a list has: its films and shows in its order. Complete is
// false when something can be missing: a source that did not answer, one that
// gives only a part, titles that nobody could tell yet.
type ListReading struct {
	Titles   []core.RatingKey
	Complete bool
}

// errListEmpty is a whole reading without a title of a list that had some. A
// source that lost its answer looks the same as a list that was emptied, so it is
// not believed: whoever wants its titles to go switches the list off.
var errListEmpty = errors.New("keep: a list that had titles says that it has none")

const listColumns = `id,source,enabled,by_id,policy,most,complete_at,had,trouble,COALESCE(look_at,0),revision,created_at`

func scanList(row interface{ Scan(...any) error }) (List, error) {
	var l List
	var on, complete, created int64
	var policy string
	err := row.Scan(&l.ID, &l.Source, &on, &l.By, &policy, &l.First, &complete, &l.Had, &l.Trouble, &l.lookAt, &l.Revision, &created)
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

// reason is why the list's titles are kept, and left why those are that it wants no
// more.
func (l List) reason() Reason {
	return Reason{Reason: ReasonList, Source: strconv.FormatInt(l.ID, 10)}
}

func (l List) left() Reason { return Reason{Reason: ReasonLeft, Source: l.reason().Source} }

// listsReady is nil once lists can keep titles.
func (s *Store) listsReady(ctx context.Context) error {
	ok, err := s.applied(ctx, "keep", renumberStep, everHeldStep, showReasonsStep, showPassStep, seasonTurnStep, listStep, listRankStep)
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

// errListMoved is work for a list that began before a person chose something else
// for it. Nothing of it is written, and the next piece goes by the new choice.
var errListMoved = fmt.Errorf("keep: the list is not as it was: %w", ErrStale)

// lockListAt is lockList for work that began with l (errListMoved).
func (s *Store) lockListAt(ctx context.Context, l List) (List, error) {
	now, err := s.lockList(ctx, l.ID)
	if errors.Is(err, ErrNotFound) || err == nil && now.Revision != l.Revision {
		return List{}, errListMoved
	}
	return now, err
}

// titleOnList is a title of a list as it is stored.
type titleOnList struct {
	key   core.RatingKey
	place int
	state ListState
	on    bool
}

// ReadList makes what a reading of l says the list's, in one transaction of the
// leader, and reports whether anything of it changed; errListMoved if a person
// chose something else for the list since l was read. It writes only rows of the
// list that differ, and the place of a title only while that waits: it is the order
// they are kept in. Its keeps are not touched: one that the list wants no more is
// seen to by itself, as is one that it has again (Lists).
func (s *Store) ReadList(ctx context.Context, l List, in ListReading) (changes bool, err error) {
	err = s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		now, err := st.lockListAt(ctx, l)
		if err != nil {
			return err
		}
		if !now.On {
			return errListMoved
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		sorted, err := st.sortList(ctx, now, in)
		if err != nil {
			return err
		}
		set, args := `trouble=CASE WHEN trouble=? THEN trouble ELSE '' END,look_at=CASE WHEN look_at=? THEN CAST(? AS BIGINT) ELSE look_at END`, []any{ListNoProfile, l.lookAt, ms(at.Add(listLookEvery))}
		if in.Complete {
			set, args = set+`,complete_at=?,had=?`, append(args, ms(at), sorted.titles)
		}
		if sorted.asks { // what a person is asked is another question now
			set += `,revision=revision+1`
		}
		if changes = sorted.changes; changes || now.Trouble != ListFine {
			st.tellList()
		}
		return changed(tx.ExecContext(ctx, `UPDATE keep_lists SET `+set+` WHERE id=?`, append(args, l.ID)...))
	})
	return changes && err == nil, err
}

// sortedList is what sortList did.
type sortedList struct {
	titles  int  // of the reading
	changes bool // rows were written
	asks    bool // titles began to wait for a yes
}

// sortList gives every title of the list l, which is locked, and of a reading its
// next state (nextListed). A list that is being switched off is one whose whole
// reading has nothing.
func (s *Store) sortList(ctx context.Context, l List, in ListReading) (out sortedList, err error) {
	rows := map[core.RatingKey]titleOnList{}
	had := l.Had > 0 // some titles
	if err := s.each(ctx, `SELECT title_key,place,state,on_list FROM keep_list_titles WHERE list_id=?`, func(r *sql.Rows) error {
		var t titleOnList
		err := r.Scan(&t.key, &t.place, &t.state, &t.on)
		rows[t.key] = t
		had = had || t.on || t.state == ListKept
		return err
	}, l.ID); err != nil {
		return out, err
	}
	places := map[core.RatingKey]int{}
	for _, key := range in.Titles {
		if _, twice := places[key]; !twice && (key.Kind() == core.KindMovie || key.Kind() == core.KindShow) {
			places[key] = len(places)
		}
	}
	if l.On && in.Complete && had && len(places) == 0 {
		return out, errListEmpty
	}
	out.titles = len(places)
	counts := func(place int) bool { return l.First == 0 || place < l.First }
	imports, anew := l.CompleteAt.IsZero(), 0
	var unsure []core.RatingKey // that have waited and are not to be kept: they can have left it before
	for key := range places {
		if t, known := rows[key]; !known {
			rows[key] = titleOnList{key: key}
			anew++
		} else if t.state == ListNew {
			anew++
		}
	}
	for key, t := range rows {
		if place, on := places[key]; (t.state == ListWaiting || t.state == ListBeyond) && !(on && counts(place)) {
			unsure = append(unsure, key)
		}
	}
	left, err := s.leftByList(ctx, l, unsure)
	if err != nil {
		return out, err
	}
	asks := in.Complete && grewSuddenly(l.Had, anew)
	var write []titleOnList
	var gone []core.RatingKey
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		t := rows[key]
		if t.state == ListStopped {
			continue
		}
		place, on := places[key]
		state, _ := nextListed(listFacts{state: t.state, on: on, counts: on && counts(place), whole: in.Complete,
			admits: in.Complete || imports && l.First == 0, imports: imports, asks: asks, left: left[key]})
		next := titleOnList{key: key, place: t.place, state: state, on: on || t.on && !in.Complete}
		if on && (state == ListWaiting || state == ListAsking) {
			next.place = place
		}
		switch {
		case state == "":
			gone = append(gone, key)
		case next != t:
			write = append(write, next)
		}
		out.asks = out.asks || state == ListAsking && t.state != ListAsking
	}
	out.changes = len(write)+len(gone) > 0
	return out, s.writeListed(ctx, l.ID, write, gone)
}

// leftByList are those of keys that the list keeps and wants no more.
func (s *Store) leftByList(ctx context.Context, l List, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	r := l.left()
	for part := range slices.Chunk(keys, membersPage) {
		if err := s.each(ctx, `SELECT k.title_key FROM keep_titles k JOIN keep_reasons r ON r.keep_id=k.id WHERE k.title_key IN (`+marks(len(part))+`) AND r.reason=? AND r.source=?`, func(rows *sql.Rows) error {
			var key core.RatingKey
			err := rows.Scan(&key)
			out[key] = true
			return err
		}, append(anys(part), r.Reason, r.Source)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// writeListed writes rows of a list's titles and deletes others. A title in
// another state is not put off any more. One that a person stopped stays as it is.
func (s *Store) writeListed(ctx context.Context, list int64, rows []titleOnList, gone []core.RatingKey) error {
	for part := range slices.Chunk(rows, membersPage) {
		args := make([]any, 0, 5*len(part))
		for _, t := range part {
			args = append(args, list, t.key, t.place, t.state, store.BoolInt(t.on))
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_list_titles(list_id,title_key,place,state,on_list) VALUES `+values(len(part), 5)+`
 ON CONFLICT(list_id,title_key) DO UPDATE SET after_at=CASE WHEN keep_list_titles.state=excluded.state THEN keep_list_titles.after_at ELSE 0 END,
 place=excluded.place,state=excluded.state,on_list=excluded.on_list WHERE keep_list_titles.state<>'`+string(ListStopped)+`'`, args...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(gone, membersPage) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_list_titles WHERE list_id=? AND state<>'`+string(ListStopped)+`' AND title_key IN (`+marks(len(part))+`)`, append([]any{list}, anys(part)...)...); err != nil {
			return err
		}
	}
	return nil
}

// tellListed tells in the history of what a list does with a title.
func (s *Store) tellListed(ctx context.Context, r Reason, event string, key core.RatingKey) error {
	e := HistoryEvent{Title: key, Event: event}
	if err := s.tellReason(ctx, &e, r); err != nil {
		return err
	}
	return s.recordNow(ctx, e)
}

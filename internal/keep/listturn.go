package keep

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Lists has the lists keep what is on them, one piece at a time (Next). It is of
// one term of the leader, and used by one goroutine. Each piece is one
// transaction, so an import that is cut off anywhere goes on where it was.
//
// A list of any length is one import, and its titles become keeps a few at a
// time, the first ones first: when the work for those before is mostly done.
// Whoever has no list pays one look at an empty table.
type Lists struct {
	Store *Store // the leader's (AsLeader)
	// Read is what a list has by what Ether has stored. It asks nobody.
	Read func(ctx context.Context, source string) (ListReading, error)
	// Profile is Service.ProfileFor.
	Profile ProfileFor
	// AddsOn reports whether some account takes an add. While none does, nothing
	// new is kept: it would only be searched for.
	AddsOn func() bool
	// SeasonsInLine is how many seasons of kept shows wait for their turn to be
	// searched or to get a release, counted up to limit. Nil: not known, and then
	// only the first look at a show holds back the next one.
	SeasonsInLine func(ctx context.Context, limit int) (int, error)
	// Known reports whether every live server knows ShowStep. While one does not,
	// nothing is done.
	Known func(context.Context) (bool, error)

	filling bool // the work before was mostly done, and more is added up to listAhead
}

const (
	// listAhead is how much work for lists is made at most, and listMostlyDone how
	// little of it is left when more is. A film is one, a show not looked at yet
	// as much as the seasons it can have.
	listAhead      = 20
	listMostlyDone = 5
	listShowWork   = 5
	// listTitleRetry is when a title is tried again that could not be kept,
	// because it has no profile or the catalogue does not know it, and
	// listErrorRetry one that could not be read or written.
	listTitleRetry = 24 * time.Hour
	listErrorRetry = 10 * time.Minute
	// listAddRetry is when it is looked at again whether an add of a title that is
	// leaving is over.
	listAddRetry = time.Hour
)

// Next does one piece of work, if there is any: it reads a list whose time has
// come, sees to a title that has left its list, or keeps a title that waits. did
// says that there may be more, also beside an error, which is told of and holds up
// nothing else. Else wait is how long until the next piece is due, zero for a
// change or for the end of other work.
func (l *Lists) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := l.Store
	if err := s.listsReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_lists)`).Scan(&some); err != nil || !some {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	piece, next, err := s.nextListPiece(ctx, now, l.room)
	if err != nil {
		return false, 0, err
	}
	if piece == nil {
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return false, wait, nil
	}
	if l.Known != nil {
		if known, err := l.Known(ctx); err != nil || !known {
			return false, listErrorRetry, err
		}
	}
	switch {
	case piece.title == 0:
		var in ListReading
		if in, err = l.Read(ctx, piece.list.Source); err == nil {
			_, err = s.ReadList(ctx, piece.list.ID, in)
		}
	case piece.state == ListLeaving:
		err = s.listLeaves(ctx, piece.list.ID, piece.title)
	default:
		var profile string
		profile, err = Service{ProfileFor: l.Profile}.profile(ctx, Principal{ID: piece.list.By}, piece.title)
		if err != nil && ctx.Err() == nil {
			err = errNoProfile{err}
		} else if err == nil {
			err = s.keepListed(ctx, piece.list.ID, piece.title, profile)
		}
	}
	if err == nil {
		return true, 0, nil
	}
	if ctx.Err() != nil || errors.Is(err, ErrNotLeader) {
		return false, 0, err
	}
	later := s.putOffListed(ctx, *piece, err)
	return later == nil, 0, errors.Join(err, later)
}

// errNoProfile is a title that has no profile now, or that the catalogue does not
// know.
type errNoProfile struct{ error }

func (e errNoProfile) Unwrap() error { return e.error }

// listPiece is what is done next: a list to be read, or one title of it.
type listPiece struct {
	list  List
	title core.RatingKey
	state ListState
}

const (
	dueListSQL      = `SELECT id FROM keep_lists WHERE look_at IS NOT NULL AND look_at<=? ORDER BY look_at,id LIMIT 1`
	leavingTitleSQL = `SELECT list_id,title_key FROM keep_list_titles WHERE state='leaving' AND after_at<=? ORDER BY list_id,title_key LIMIT 1`
	waitingTitleSQL = `SELECT list_id,title_key FROM keep_list_titles WHERE state='waiting' AND after_at<=? ORDER BY place,list_id LIMIT 1`
	nextListSQL     = `SELECT MIN(at) FROM (SELECT MIN(look_at) AS at FROM keep_lists UNION ALL SELECT MIN(after_at) FROM keep_list_titles WHERE after_at>?) AS next`
)

// nextListPiece is the next piece of work, or when there is one again. room is
// asked only for a title that waits.
func (s *Store) nextListPiece(ctx context.Context, now time.Time, room func(context.Context, time.Time) (bool, error)) (*listPiece, time.Time, error) {
	of := func(id int64, title core.RatingKey, state ListState) (*listPiece, time.Time, error) {
		l, err := scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE id=?`, id))
		return &listPiece{list: l, title: title, state: state}, time.Time{}, err
	}
	var id int64
	var title core.RatingKey
	err := s.db.QueryRowContext(ctx, dueListSQL, ms(now)).Scan(&id)
	if err == nil {
		return of(id, 0, "")
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err = s.db.QueryRowContext(ctx, leavingTitleSQL, ms(now)).Scan(&id, &title); err == nil {
			return of(id, title, ListLeaving)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err = s.db.QueryRowContext(ctx, waitingTitleSQL, ms(now)).Scan(&id, &title); err == nil {
			if ok, err := room(ctx, now); err != nil {
				return nil, time.Time{}, err
			} else if ok {
				return of(id, title, ListWaiting)
			}
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, err
	}
	var next sql.NullInt64
	err = s.db.QueryRowContext(ctx, nextListSQL, ms(now)).Scan(&next)
	return nil, fromMS(next.Int64), err
}

// room reports whether another title may be kept now.
func (l *Lists) room(ctx context.Context, now time.Time) (bool, error) {
	if l.AddsOn != nil && !l.AddsOn() {
		return false, nil
	}
	work, err := l.Store.listWork(ctx, now)
	if err != nil {
		return false, err
	}
	if work < listAhead && l.SeasonsInLine != nil {
		seasons, err := l.SeasonsInLine(ctx, listAhead)
		if err != nil {
			return false, err
		}
		work += seasons
	}
	switch {
	case work >= listAhead:
		l.filling = false
	case work < listMostlyDone:
		l.filling = true
	}
	return l.filling, nil
}

// The work that is under way for lists, each count up to a limit: jobs that are
// due, or tried again within the hour because something failed or was in the way,
// those that wait for room on an account, and shows that are to be looked at. A
// title that is not out, has no release or is downloading is not work.
const (
	listJobsDueSQL  = `SELECT COUNT(*) FROM (SELECT 1 AS n FROM keep_jobs WHERE rank=1 AND due_at IS NOT NULL AND due_at<=? AND (due_at<=? OR outcome='waiting') LIMIT ?) AS due`
	listShowsDueSQL = `SELECT COUNT(*) FROM (SELECT 1 AS n FROM keep_titles WHERE look_at IS NOT NULL AND look_at<=? LIMIT ?) AS shows`
)

func listJobsFullSQL(d store.Dialect) string {
	from := `keep_jobs`
	if d == store.SQLite { // its statistics favour the jobs of the rank
		from += ` INDEXED BY keep_jobs_wait_account`
	}
	return `SELECT COUNT(*) FROM (SELECT 1 AS n FROM ` + from + ` WHERE wait_account_fp<>'' AND status='waiting' AND rank=1 AND due_at>? LIMIT ?) AS waiting`
}

func (s *Store) listWork(ctx context.Context, now time.Time) (work int, err error) {
	var due, full, shows int
	if err := s.db.QueryRowContext(ctx, listJobsDueSQL, ms(now.Add(time.Hour)), ms(now), listAhead).Scan(&due); err != nil {
		return 0, err
	}
	if err := s.db.QueryRowContext(ctx, listJobsFullSQL(store.DialectOf(s.pool)), ms(now.Add(time.Hour)), listAhead).Scan(&full); err != nil {
		return 0, err
	}
	err = s.db.QueryRowContext(ctx, listShowsDueSQL, ms(now), listAhead).Scan(&shows)
	return due + full + listShowWork*shows, err
}

// listTitle locks a list and has do work on one of its titles, if that has the
// state still, in a transaction of the leader that tells nobody to start: the
// leader itself goes on.
func (s *Store) listTitle(ctx context.Context, id int64, key core.RatingKey, state ListState, do func(*Store, List) (ListState, error)) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		l, err := st.lockList(ctx, id)
		if err != nil {
			return err
		}
		var is ListState
		err = tx.QueryRowContext(ctx, `SELECT state FROM keep_list_titles WHERE list_id=? AND title_key=?`, id, key).Scan(&is)
		if errors.Is(err, sql.ErrNoRows) || err == nil && is != state {
			return nil // a person was quicker
		}
		if err != nil {
			return err
		}
		next, err := do(st, l)
		if err != nil {
			return err
		}
		st.tellList()
		if next == "" {
			return st.writeListed(ctx, id, nil, []core.RatingKey{key})
		}
		return changed(tx.ExecContext(ctx, `UPDATE keep_list_titles SET state=?,after_at=0 WHERE list_id=? AND title_key=?`, next, id, key))
	})
}

// keepListed keeps a title that waits. One that is kept already only gets the list
// as another reason: neither its profile nor how much of a show is kept changes.
func (s *Store) keepListed(ctx context.Context, id int64, key core.RatingKey, profile string) error {
	return s.listTitle(ctx, id, key, ListWaiting, func(st *Store, l List) (ListState, error) {
		k := Keep{TitleKey: key, Scope: scopeOf(key), Slot: AutoSlot, Profile: profile}
		if k.Scope == ScopeShow {
			_, err := st.keepShow(ctx, k, ShowPolicy{Policy: l.Shows, Feeds: true, Auto: true}, l.reason(), nil)
			return ListKept, err
		}
		_, err := st.add(ctx, k, l.reason(), rand.Text())
		return ListKept, err
	})
}

// listLeaves sees to a title that its list does not have any more (nextListed),
// with the title locked.
func (s *Store) listLeaves(ctx context.Context, id int64, key core.RatingKey) error {
	again := false
	err := s.listTitle(ctx, id, key, ListLeaving, func(st *Store, l List) (ListState, error) {
		k, err := scanKeep(st.db.QueryRowContext(ctx, `UPDATE keep_titles SET revision=revision WHERE title_key=? AND scope=? AND slot=? RETURNING `+keepColumns, key, scopeOf(key), AutoSlot))
		if errors.Is(err, ErrNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		f, err := st.leavingFacts(ctx, l, k)
		if err != nil {
			return "", err
		}
		next, move := nextListed(f)
		switch move {
		case listRelease:
			_, _, err = st.removeReason(ctx, k.ID, l.reason())
		case listRest:
			if err = st.rest(ctx, k); err == nil {
				err = st.tellListed(ctx, l, EventListLeft, key)
			}
		default:
			again = true
		}
		return next, err
	})
	if err == nil && again {
		err = s.putOffListed(ctx, listPiece{list: List{ID: id}, title: key}, nil)
	}
	return err
}

// leavingFacts asks of a keep, which is locked, what decides when its list l does
// not have the title any more.
func (s *Store) leavingFacts(ctx context.Context, l List, k Keep) (listFacts, error) {
	f := listFacts{state: ListLeaving, whole: true, locked: true}
	r := l.reason()
	of, args := `=?`, []any{any(k.ID)}
	if k.Scope == ScopeShow {
		// Of its episodes those that nobody else keeps.
		of, args = ` IN (SELECT r.keep_id FROM keep_reasons r WHERE `+showOnlySQL+` AND r.source=?)`, []any{showReason(k.ID).Source}
	}
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_titles t JOIN keep_reasons w ON w.keep_id=t.id WHERE t.id=? AND NOT (w.reason=? AND w.source=?) AND `+liveSQL+`)`,
		k.ID, r.Reason, r.Source).Scan(&f.others); err != nil {
		return f, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_bindings b WHERE `+everHeldSQL+` AND b.keep_id`+of+`)`, args...).Scan(&f.held); err != nil {
		return f, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_dispatches WHERE keep_id`+of+`)`, args...).Scan(&f.adding)
	return f, err
}

// rest ends whatever is under way for a keep that wants nothing from now on, with
// what it warns of. The next pass of a show ends the episodes it does not hold.
func (s *Store) rest(ctx context.Context, k Keep) error {
	if k.Scope == ScopeShow {
		if err := s.dropJobs(ctx, `keep_id IN (`+showEpisodesSQL+`) AND NOT `+listedSQL("keep_jobs.keep_id"), showReason(k.ID).Source); err != nil {
			return err
		}
		if err := s.evidence(ctx, s.db, EvidenceShow(k.ID)); err != nil {
			return err
		}
		return s.showChanged(ctx, k.ID)
	}
	if err := s.dropJobs(ctx, `keep_id=?`, k.ID); err != nil {
		return err
	}
	return s.evidence(ctx, s.db, EvidenceKeep(k.ID))
}

// putOffListed has a piece of work done later: that failed with why, or that waits
// for an open add (nil).
func (s *Store) putOffListed(ctx context.Context, p listPiece, why error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		at, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if p.title == 0 {
			_, err = tx.ExecContext(ctx, `UPDATE keep_lists SET look_at=? WHERE id=? AND enabled=1`, ms(at.Add(listErrorRetry)), p.list.ID)
			return err
		}
		wait := listErrorRetry
		if none := (errNoProfile{}); why == nil {
			wait = listAddRetry
		} else if errors.As(why, &none) {
			wait = listTitleRetry
		}
		_, err = tx.ExecContext(ctx, `UPDATE keep_list_titles SET after_at=? WHERE list_id=? AND title_key=?`, ms(at.Add(wait)), p.list.ID, p.title)
		return err
	})
}

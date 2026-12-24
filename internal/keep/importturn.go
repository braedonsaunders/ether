package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Imports brings in what the imports have, one piece at a time (Next). It is of one term
// of the leader, and used by one goroutine. Each piece ends in one transaction, so an
// import that is cut off anywhere goes on where it was.
type Imports struct {
	Store *Store // the leader's (AsLeader)
	// Resolve is the title's key by its ids, ErrNotFound if there is none by them; any
	// other error says that nobody could tell.
	Resolve func(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error)
	// Read reads of a title of the server source what is not known yet: a show's episodes
	// and files, and what each file is a link to.
	Read func(ctx context.Context, source string, item int, t ImportTitle) (ImportTitle, error)
	// Came says how files came in, by the server's ids of them (ImportCopy.File): of each
	// its hash, name and paths. One that is missing has no record.
	Came func(ctx context.Context, source string, files map[int]bool) (map[int]ImportCopy, error)
	// Episodes is what the catalogue has stored of a show. Load has it read these seasons
	// from their provider.
	Episodes func(context.Context, core.RatingKey) (core.EpisodeList, error)
	Load     func(ctx context.Context, show core.RatingKey, seasons []int) error
	// Find looks for copies on the accounts and adds nothing (match.Finder). Prepare is
	// said while a server is read, Forget once there is no import any more.
	Find    func(context.Context, []ImportWant) (ImportFound, error)
	Prepare func(context.Context)
	Forget  func()
	// Profile is Service.ProfileFor, AddsOn as with Lists, Known whether every live server
	// knows ImportStep.
	Profile ProfileFor
	AddsOn  func() bool
	Known   func(context.Context) (bool, error)

	filling filling
}

// ImportWant is a title to look for by what a server knows of its file.
type ImportWant struct {
	Title core.RatingKey
	Copy  ImportCopy
}

// ImportFound is what is on the accounts, until it is closed.
type ImportFound interface {
	Has(core.RatingKey) bool
	// Bindings proves the copies of these titles.
	Bindings(context.Context, []core.RatingKey) ([]ImportBinding, error)
	Close()
}

// ImportBinding binds titles to one torrent that was found. Of the vacancy of each only
// the title is known.
type ImportBinding struct {
	Hold   Hold
	Routes []Route
	Fills  []Fill
	Check  func() error
}

func (s *Store) bindFound(ctx context.Context, show int64, b ImportBinding, vacant map[int64]Vacancy) ([]int64, error) {
	by := map[core.RatingKey]Vacancy{}
	for _, v := range vacant {
		by[v.TitleKey] = v
	}
	var fills []Fill
	for _, f := range b.Fills {
		if v, ok := by[f.TitleKey]; ok {
			f.Vacancy = v
			fills = append(fills, f)
		}
	}
	return s.bindPage(ctx, show, SeasonSeen{}, b.Hold, b.Routes, fills, b.Check)
}

const (
	// importWait is how long a title is put off whose account or server did not answer,
	// importSoon after a first failure of another kind.
	importWait = 10 * time.Minute
	importSoon = time.Minute
	// importTries is how often a title is read there before it is left out.
	importTries = 3
	// importTurns is how often in a row bringing a title in can fail before its copies are
	// looked for no more (importRow.after).
	importTurns = 10
	// importForget is how long an import waits for its confirmation.
	importForget = 7 * 24 * time.Hour
	importPage   = 100
)

// AccountsUnread is why an import cannot tell yet whether a copy is there: these accounts,
// by their provider ids, cannot be read now.
type AccountsUnread struct {
	Providers []string
	Err       error
}

func (e *AccountsUnread) Error() string { return "keep: an account cannot be read: " + e.Err.Error() }
func (e *AccountsUnread) Unwrap() error { return e.Err }

type importRow struct {
	id     int64
	source string
	item   int
	key    core.RatingKey
	by     int64
	step   int
	tries  int
	disk   bool
	ImportTitle
	profile string
}

// importTurn is what comes after a title that was confirmed could not be brought in.
type importTurn int

const (
	tryAgain   importTurn = iota // it waits and is tried again
	lookNoMore                   // its copies are looked for no more: it is kept as a missing one
	letGo                        // its row goes: it cannot be kept, or is kept already
)

// after says what comes after r failed because of why. An account is waited for as long as
// it takes: in the end nobody waits for it any more (debrid.KeepInventory.Left), or a
// person stops the import. Anything else may fail importTurns times in a row, and once
// more without the look.
func (r importRow) after(why error) importTurn {
	var unread *AccountsUnread
	switch {
	case errors.As(why, &unread) || r.tries+1 < importTurns:
		return tryAgain
	case r.tries+1 == importTurns && r.step != ImportKept:
		return lookNoMore
	}
	return letGo
}

const importColumns = `id,source,item,title_key,by_id,step,tries,disk,profile,detail`

func scanImport(row interface{ Scan(...any) error }) (r importRow, err error) {
	var detail string
	if err = row.Scan(&r.id, &r.source, &r.item, &r.key, &r.by, &r.step, &r.tries, &r.disk, &r.profile, &detail); err == nil {
		err = json.Unmarshal([]byte(detail), &r.ImportTitle)
	}
	return r, err
}

// importing are the shows that an import has kept and not bound yet. Nothing is searched
// for them until then. They are one or two at most: a show goes on before the next is kept.
func (s *Store) importing(ctx context.Context) (map[core.RatingKey]bool, error) {
	if ok, err := s.applied(ctx, "keep", importStep); err != nil || !ok {
		return nil, err
	}
	var out map[core.RatingKey]bool
	return out, s.each(ctx, `SELECT title_key FROM keep_imports WHERE step=?`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		if out == nil {
			out = map[core.RatingKey]bool{}
		}
		out[key] = true
		return err
	}, ImportKept)
}

// Next does one piece of work, if there is any. did says that there may be more, also
// beside an error, which is told of and holds up nothing else. Else wait is how long until
// the next piece is due, zero for a change.
func (i *Imports) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := i.Store
	if err := s.importReady(ctx); err != nil {
		if errors.Is(err, ErrPending) {
			err = nil
		}
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports)`).Scan(&some); err != nil {
		return false, 0, err
	}
	if !some {
		i.Forget()
		return false, 0, nil
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	if i.Known != nil {
		if known, err := i.Known(ctx); err != nil || !known {
			return false, importWait, err
		}
	}
	if err := s.forgetImports(ctx, now.Add(-importForget)); err != nil {
		return false, 0, err
	}
	room, err := i.room(ctx, now)
	if err != nil {
		return false, 0, err
	}
	r, next, err := s.nextImport(ctx, now, room)
	if err != nil {
		return false, 0, err
	}
	if r == nil {
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return false, wait, nil
	}
	switch r.step {
	case ImportRead:
		err = i.read(ctx, *r)
	case ImportHistory:
		err = i.history(ctx, *r)
	default:
		err = i.bring(ctx, r, now, room)
	}
	switch {
	case err == nil || errors.Is(err, errImportMoved):
		return true, 0, nil
	case ctx.Err() != nil || errors.Is(err, ErrNotLeader):
		return false, 0, err
	}
	told, later := s.putOffImport(ctx, *r, now, err)
	return later == nil, 0, errors.Join(told, later)
}

// room reports whether a title may be kept now that is not on the accounts: while there
// is little work of any kind (Lists.room). Its job is a person's, so that nothing else
// lets those of others go first.
func (i *Imports) room(ctx context.Context, now time.Time) (bool, error) {
	if i.AddsOn != nil && !i.AddsOn() {
		return false, nil
	}
	work, err := i.Store.allWork(ctx, now)
	return err == nil && i.filling.room(work), err
}

// nextImport is the row whose turn it is, or when there is one again: what a person waits
// to see first, then a show that is half brought in, then what is to be looked for, then
// what waits for room. A server's history is read once all of its titles are.
func (s *Store) nextImport(ctx context.Context, now time.Time, room bool) (*importRow, time.Time, error) {
	order := []int{ImportRead, ImportHistory, ImportKept, ImportConfirmed}
	if room {
		order = append(order, ImportMissing)
	}
	for _, step := range order {
		q := `SELECT ` + importColumns + ` FROM keep_imports i WHERE step=? AND after_at<=?`
		if step == ImportHistory {
			q += fmt.Sprintf(` AND NOT EXISTS(SELECT 1 FROM keep_imports x WHERE x.source=i.source AND x.step=%d)`, ImportRead)
		}
		r, err := scanImport(s.db.QueryRowContext(ctx, q+` ORDER BY after_at,id LIMIT 1`, step, ms(now)))
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return &r, time.Time{}, err
		}
	}
	var next sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT MIN(after_at) FROM keep_imports WHERE after_at>? AND step<>?`, ms(now), ImportReady).Scan(&next)
	if err == nil && !room {
		var waiting bool
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports WHERE step=?)`, ImportMissing).Scan(&waiting)
		if at := ms(now.Add(importSoon)); waiting && (!next.Valid || next.Int64 > at) {
			next = sql.NullInt64{Int64: at, Valid: true} // what room there is nobody tells
		}
	}
	return nil, fromMS(next.Int64), err
}

// errImportMoved is work for a title of an import that is not as it was when it began.
var errImportMoved = fmt.Errorf("keep: the import is not as it was: %w", ErrStale)

// importTx has do write what becomes of a row in a transaction of the leader, with the
// import of its server locked before any title (locks.go). errImportMoved if a person
// stopped the import meanwhile.
func (s *Store) importTx(ctx context.Context, r importRow, do func(*Store) error) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		st.quiet = true
		if err := st.lockImport(ctx, tx, r.source); err != nil {
			return err
		}
		var there bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_imports WHERE id=? AND step=?)`, r.id, r.step).Scan(&there); err != nil {
			return err
		} else if !there {
			return errImportMoved
		}
		return do(st)
	})
}

// forgetImports drops what was read before then and never confirmed.
func (s *Store) forgetImports(ctx context.Context, before time.Time) error {
	const old = ` FROM keep_imports WHERE step<=? AND created_at<?`
	var sources []string
	if err := s.each(ctx, `SELECT DISTINCT source`+old, func(rows *sql.Rows) error {
		var source string
		err := rows.Scan(&source)
		sources = append(sources, source)
		return err
	}, ImportReady, ms(before)); err != nil {
		return err
	}
	for _, source := range sources {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			if err := s.lockImport(ctx, tx, source); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE`+old+` AND source=?`, ImportReady, ms(before), source)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) endImport(ctx context.Context, r importRow) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_imports WHERE id=?`, r.id)
	return err
}

func (s *Store) stepImport(ctx context.Context, r importRow, step int) error {
	r.Waits = nil
	detail, err := json.Marshal(r.ImportTitle)
	if err != nil {
		return err
	}
	tries := 0
	if r.tries >= importTurns {
		tries = r.tries // it is looked for no more
	}
	_, err = s.db.ExecContext(ctx, `UPDATE keep_imports SET step=?,title_key=?,detail=?,after_at=0,tries=? WHERE id=?`, step, r.key, string(detail), tries, r.id)
	return err
}

// putOffImport does what comes after a failure, and returns what is to be told of it.
func (s *Store) putOffImport(ctx context.Context, r importRow, now time.Time, why error) (told, err error) {
	wait, next, try := importWait, tryAgain, 1
	if r.tries == 0 && r.step <= ImportHistory || errors.Is(why, ErrStale) {
		wait = importSoon
	}
	told, r.Waits = why, nil
	if r.step >= ImportConfirmed {
		next = r.after(why)
		var unread *AccountsUnread
		if errors.As(why, &unread) {
			r.Waits, try = unread.Providers, 0
		}
	}
	switch { // without %w: one that was stale is told of too
	case next == lookNoMore || next == letGo && r.step == ImportKept:
		told = fmt.Errorf("keep: the import looks no more for the copies of %q: %v", r.Name, why)
	case next == letGo:
		told = fmt.Errorf("keep: the import cannot bring in %q: %v", r.Name, why)
	}
	detail, err := json.Marshal(r.ImportTitle)
	if err != nil {
		return told, err
	}
	err = s.importTx(ctx, r, func(st *Store) (err error) {
		switch at := ms(now.Add(wait)); {
		case next == letGo:
			return st.endImport(ctx, r)
		case next == lookNoMore:
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=0,tries=?,detail=? WHERE id=?`, importTurns, string(detail), r.id)
		case r.step == ImportHistory: // it is read for all of them
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=?,tries=tries+1 WHERE source=? AND step=?`, at, r.source, r.step)
		default:
			_, err = st.db.ExecContext(ctx, `UPDATE keep_imports SET after_at=?,tries=tries+?,detail=? WHERE id=?`, at, try, string(detail), r.id)
		}
		return err
	})
	if errors.Is(err, errImportMoved) {
		return why, nil
	}
	return told, err
}

// read finds out which title it is and what the server has of it. One that is kept
// already is not read any further, and one that cannot be read is left out in the end.
func (i *Imports) read(ctx context.Context, r importRow) error {
	last := r.tries+1 >= importTries
	leave := func(why ImportProblem) error {
		r.Problem, r.key = why, 0
		return i.Store.importTx(ctx, r, func(st *Store) error { return st.stepImport(ctx, r, ImportReady) })
	}
	i.Prepare(ctx)
	key, err := i.Resolve(ctx, r.Show, r.IDs)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return leave(ImportUnknown)
	case err != nil && last && ctx.Err() == nil:
		return leave(ImportUnread)
	case err != nil:
		return err
	}
	r.key = key
	if kept, err := i.Store.keptAlready(ctx, key); err != nil {
		return err
	} else if kept {
		return i.Store.importTx(ctx, r, func(st *Store) error { return st.stepImport(ctx, r, ImportReady) })
	}
	t, err := i.Read(ctx, r.source, r.item, r.ImportTitle)
	if err == nil && key.Kind() == core.KindShow {
		err = i.tell(ctx, key, &t)
	}
	if err != nil {
		if last && ctx.Err() == nil {
			return leave(ImportUnread)
		}
		return err
	}
	r.ImportTitle = t
	step := ImportReady
	if len(t.Copies) > 0 {
		step = ImportHistory
	}
	return i.Store.importTx(ctx, r, func(st *Store) error { return st.stepImport(ctx, r, step) })
}

// tell notes which episodes of t nobody here can tell. Those of a season that the
// catalogue has not loaded are asked for once.
func (i *Imports) tell(ctx context.Context, show core.RatingKey, t *ImportTitle) error {
	for loaded := false; ; loaded = true {
		list, err := i.Episodes(ctx, show)
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
		t.Unknown = nil
		var seasons []int
		for n, at := range importedEpisodes(t.Episodes, list.Episodes) {
			// What is neither wanted nor there nobody misses.
			e := t.Episodes[n]
			if at >= 0 || !e.Wanted && e.File == 0 {
				continue
			}
			t.Unknown = append(t.Unknown, fmt.Sprintf("S%02dE%02d", e.Season, e.Episode))
			if !slices.Contains(seasons, e.Season) && !slices.ContainsFunc(list.Seasons, func(l core.ListedSeason) bool { return l.Season == e.Season && l.Whole }) {
				seasons = append(seasons, e.Season)
			}
		}
		if loaded || len(seasons) == 0 {
			return nil
		}
		if err := i.Load(ctx, show, seasons); err != nil {
			return err
		}
	}
}

func (s *Store) keptAlready(ctx context.Context, key core.RatingKey) (kept bool, err error) {
	return kept, s.db.QueryRowContext(ctx, `SELECT `+strings.Replace(importKeptSQL, `i.title_key`, `?`, 1), key).Scan(&kept)
}

// history has all titles of a server know how their files came in.
func (i *Imports) history(ctx context.Context, first importRow) error {
	var rows []importRow
	files := map[int]bool{}
	if err := i.Store.each(ctx, `SELECT `+importColumns+` FROM keep_imports WHERE source=? AND step=? ORDER BY id`, func(q *sql.Rows) error {
		r, err := scanImport(q)
		for _, c := range r.Copies {
			files[c.File] = true
		}
		rows = append(rows, r)
		return err
	}, first.source, ImportHistory); err != nil {
		return err
	}
	came, err := i.Came(ctx, first.source, files)
	if err != nil {
		return err
	}
	for part := range slices.Chunk(rows, importPage) {
		if err := i.Store.importTx(ctx, part[0], func(st *Store) error {
			for _, r := range part {
				for n, c := range r.Copies {
					how := came[c.File]
					c.Hash, c.Other = how.Hash, how.Other
					if c.Name == "" {
						c.Name = how.Name
					}
					c.From = append(how.From, c.From...)
					r.Copies[n] = c
				}
				if err := st.stepImport(ctx, r, ImportReady); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// bring looks for the copies of a title and then keeps it: what is found is bound, and
// what is not is missing like that of any other title. One that is not wanted there is
// kept only for what is found of it, and one that is kept here already stays as it is.
func (i *Imports) bring(ctx context.Context, r *importRow, now time.Time, room bool) error {
	s := i.Store
	if r.step != ImportKept {
		if kept, err := s.keptAlready(ctx, r.key); err != nil {
			return err
		} else if kept {
			return s.importTx(ctx, *r, func(st *Store) error { return st.endImport(ctx, *r) })
		}
		if r.profile == "" {
			var err error
			if r.profile, err = (Service{ProfileFor: i.Profile}).profile(ctx, Principal{ID: r.by}, r.key); err != nil {
				return err
			}
		}
	}
	if r.key.Kind() == core.KindShow {
		return i.bringShow(ctx, r, now, room)
	}
	var c ImportCopy
	if len(r.Copies) > 0 {
		c = r.Copies[0]
	}
	found, err := i.look(ctx, *r, []ImportWant{{r.key, c}})
	if err != nil {
		return err
	}
	defer found.Close()
	missing := !found.Has(r.key)
	wanted := r.Wanted && (r.disk || len(r.Copies) == 0 || c.Known())
	switch {
	case missing && !wanted:
		return s.importTx(ctx, *r, func(st *Store) error { return st.endImport(ctx, *r) })
	case missing && !room && r.step != ImportMissing:
		return s.importTx(ctx, *r, func(st *Store) error { return st.stepImport(ctx, *r, ImportMissing) })
	}
	var bs []ImportBinding
	if !missing {
		if bs, err = found.Bindings(ctx, []core.RatingKey{r.key}); err != nil {
			return err
		}
	}
	return s.importTx(ctx, *r, func(st *Store) error {
		if kept, err := st.keptAlready(ctx, r.key); err != nil || kept {
			return cmp.Or(err, errImportMoved)
		}
		k, err := st.add(ctx, Keep{TitleKey: r.key, Scope: ScopeTitle, Slot: AutoSlot, Profile: r.profile}, Principal{ID: r.by}.reason(), "")
		if errors.Is(err, ErrAlreadyKept) {
			return errImportMoved // at another profile
		}
		if err != nil {
			return err
		}
		if reasons, err := st.Reasons(ctx, k.ID); err != nil || len(reasons) > 1 {
			return cmp.Or(err, errImportMoved) // somebody kept it just now
		}
		if missing {
			// Due now it comes after what people asked for before.
			at, err := st.DatabaseTime(ctx)
			if err != nil {
				return err
			}
			if _, err := st.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: rand.Text(), RetryAt: at}); err != nil {
				return err
			}
			return st.endImport(ctx, *r)
		}
		vacant, err := st.Vacancies(ctx, []int64{k.ID})
		if err != nil {
			return err
		}
		for _, b := range bs {
			bound, err := st.bindFound(ctx, 0, b, vacant)
			if err != nil {
				return err
			}
			if len(bound) > 0 {
				return st.endImport(ctx, *r)
			}
		}
		return ErrStale
	})
}

// look is Find without the titles there is nothing to look for by. It finds nothing for a
// row that failed too often.
func (i *Imports) look(ctx context.Context, r importRow, wants []ImportWant) (ImportFound, error) {
	if r.tries >= importTurns {
		return nothingFound{}, nil
	}
	wants = slices.DeleteFunc(wants, func(w ImportWant) bool { return !w.Copy.Known() })
	if len(wants) == 0 {
		return nothingFound{}, nil
	}
	return i.Find(ctx, wants)
}

type nothingFound struct{}

func (nothingFound) Has(core.RatingKey) bool { return false }
func (nothingFound) Bindings(context.Context, []core.RatingKey) ([]ImportBinding, error) {
	return nil, nil
}
func (nothingFound) Close() {}

// bringShow keeps a show with its flags, has its pass make the episodes and binds what
// was found of them. Until its row is gone nothing is searched for it (importing).
func (i *Imports) bringShow(ctx context.Context, r *importRow, now time.Time, room bool) error {
	s := i.Store
	list, err := i.Episodes(ctx, r.key)
	if err != nil {
		return err
	}
	var wants []ImportWant
	at := importedEpisodes(r.Episodes, list.Episodes)
	for n, e := range r.Episodes {
		if c := r.copyAt(e.File); c != nil && at[n] >= 0 {
			wants = append(wants, ImportWant{list.Episodes[at[n]].Key, *c})
		}
	}
	found, err := i.look(ctx, *r, wants)
	if err != nil {
		return err
	}
	defer found.Close()
	if r.step != ImportKept {
		on, lacks := map[core.RatingKey]bool{}, false
		for n, e := range r.Episodes {
			if at[n] < 0 {
				continue
			}
			key, c := list.Episodes[at[n]].Key, r.copyAt(e.File)
			has := found.Has(key)
			on[key] = has || r.Wanted && e.Wanted && (c == nil || r.disk || c.Known())
			aired := list.Episodes[at[n]].AirDate
			lacks = lacks || on[key] && !has && !aired.IsZero() && !aired.After(now)
		}
		end := !r.Wanted && !slices.ContainsFunc(wants, func(w ImportWant) bool { return found.Has(w.Title) })
		if err := s.importTx(ctx, *r, func(st *Store) error {
			if end {
				return st.endImport(ctx, *r)
			}
			if lacks && !room && r.step != ImportMissing {
				return st.stepImport(ctx, *r, ImportMissing)
			}
			if err := st.keepImported(ctx, *r, list, on, now); errors.Is(err, ErrStale) {
				return st.endImport(ctx, *r) // somebody keeps it since
			} else if err != nil {
				return err
			}
			return st.stepImport(ctx, *r, ImportKept)
		}); err != nil || end || lacks && !room && r.step != ImportMissing {
			return err
		}
		if r.step = ImportKept; r.tries < importTurns {
			r.tries = 0 // as stepImport has it
		}
	}
	sh, err := s.findShow(ctx, r.key)
	if err != nil {
		return err
	}
	if !sh.kept { // or it was let go meanwhile
		return s.importTx(ctx, *r, func(st *Store) error { return st.endImport(ctx, *r) })
	}
	for done := false; !done; {
		if _, done, err = s.ReconcileShow(ctx, sh.id, i.Episodes, importPage); err != nil {
			return err
		}
	}
	keeps, err := s.readShowKeeps(ctx, sh.id)
	if err != nil {
		return err
	}
	var ids []int64
	for _, k := range keeps {
		if found.Has(k.key) {
			ids = append(ids, k.id)
		}
	}
	vacant, err := s.Vacancies(ctx, ids)
	if err != nil {
		return err
	}
	var open []core.RatingKey
	for _, v := range vacant {
		open = append(open, v.TitleKey)
	}
	slices.Sort(open)
	bs, err := found.Bindings(ctx, open)
	if err != nil {
		return err
	}
	for _, b := range bs {
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			_, err := s.WithTx(tx).bindFound(ctx, sh.id, b, vacant)
			return err
		}); err != nil {
			return err
		}
	}
	return s.importTx(ctx, *r, func(st *Store) error { return st.endImport(ctx, *r) })
}

// keepImported keeps the show of r as it is wanted there. on are the episodes of the list
// that the server has, and whether each comes: one that the policy says something else of
// is switched on or off by itself. ErrStale if somebody keeps the show since.
func (s *Store) keepImported(ctx context.Context, r importRow, list core.EpisodeList, on map[core.RatingKey]bool, now time.Time) error {
	want := ShowPolicy{Feeds: true, Auto: true}
	if r.Wanted {
		want.Policy = r.Shows.since(Policy{}, now)
	}
	k, err := s.keepShowAs(ctx, Keep{TitleKey: r.key, Scope: ScopeShow, Slot: AutoSlot, Profile: r.profile}, want, Principal{ID: r.by}.reason(), nil, true)
	if err != nil {
		return err
	}
	e := showRow{key: r.key, by: list.Order.Normalized().Source, policy: want, kept: true}.with(list, nil, nil)
	for _, m := range inOrder(e.members) {
		yes, there := on[m.key]
		if !there || yes == e.wants(want.Policy, m) {
			continue
		}
		choice := choiceOff
		if yes {
			choice = choiceOn
		}
		if _, err := s.say(ctx, k.ID, m.who(), choice); err != nil {
			return err
		}
	}
	return nil
}

// importedEpisodes says which episode of the show's list each of from is: the one with
// its TVDB id; without an id on either side the one with its number, if it came out on
// the same day. It guesses nothing: -1 for any other. An episode of the list is only
// one of from.
func importedEpisodes(from []ImportEpisode, list []core.ListedEpisode) []int {
	type number struct{ season, episode int }
	byID, byNumber := map[int64]int{}, map[number]int{}
	for i, e := range list {
		if e.IDs.TVDB > 0 {
			byID[e.IDs.TVDB] = i
		}
		byNumber[number{e.Season, e.Episode}] = i
	}
	out, taken := make([]int, len(from)), map[int]bool{}
	for i, e := range from {
		out[i] = -1
		at, ok := byID[e.TVDB]
		if !ok || e.TVDB <= 0 {
			at, ok = byNumber[number{e.Season, e.Episode}]
			ok = ok && (e.TVDB <= 0 || list[at].IDs.TVDB <= 0) && e.Aired != "" && !list[at].AirDate.IsZero() && list[at].AirDate.UTC().Format(time.DateOnly) == strings.TrimSpace(e.Aired)
		}
		if ok && !taken[at] {
			out[i], taken[at] = at, true
		}
	}
	return out
}

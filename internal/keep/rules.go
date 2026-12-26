package keep

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A title that has used its tries stops for good (tries.go), for a search that goes by the same
// rules finds the same releases. Once its rules are others, because somebody edited its profile
// or gave it another one, it is searched for anew. A job has the rules that it last searched by
// (addJob, Store.Judged), so the stopped titles whose rules are not those of today are themselves
// the line, and the database says each time which are next (stopped). Whoever is looked at gets
// the rules of today, in the transaction that begins its search or finds that it may have none: the
// line only gets shorter, and no title is searched for twice for one change. Nothing else is
// stored, so a restart goes on with it, and an edit that is taken back ends it.
//
// Nobody waits for these titles, and there can be hundreds. So they are searched for as those of
// a list of titles are, on the lists' part of a day and behind what people wait for, a few at a
// time, and none is begun while a list that a person began has a title to begin
// (Walks.SearchChanged).

// rulesColumn are the rules, "" while they are not known. An older server does not write them. The
// index has the jobs of stoppedSQL.
const rulesColumn = `
ALTER TABLE keep_jobs ADD COLUMN rules TEXT NOT NULL DEFAULT '';
CREATE INDEX keep_jobs_stopped ON keep_jobs(id) WHERE ` + stoppedJobsSQL + `;`

const stoppedJobsSQL = `status='failed' AND outcome='exhausted' AND reason='' AND adds>0 AND kind IN ('add','retry','put-back')`

// RulesStep is what every server knows that writes down the rules of a search.
const RulesStep = rulesStep

const (
	// rulesBatch is the batch of the jobs that begin because the rules are others.
	rulesBatch = listBatch + "rules"
	// rulesWaiting is how many titles may wait for their turn or for room at most when another one
	// is begun, by the count of a list (walkWaitingSQL). It is half of what a list rests at, so that
	// these titles alone never have one rest.
	rulesWaiting = walkWaiting / 2
)

// KnownRetry is how soon it is asked again whether an older server has left.
const KnownRetry = knownRetry

type rulesSetting struct {
	of    func() map[string]string
	known func(context.Context) (bool, error)
}

// SetRules gives the store what names the rules that a search with each profile goes by, "" where
// nobody can say: a mark up to a colon that says how the names were made, and the name. It is
// asked in transactions, and must not read the database. Nothing is searched for anew before known
// says that every server that is up knows RulesStep.
func (s *Store) SetRules(of func() map[string]string, known func(context.Context) (bool, error)) {
	s.changes.rules = rulesSetting{of, known}
}

// Rules names the rules of a profile now, "" if nobody knows.
func (s *Store) Rules(profile string) string {
	if s.changes.rules.of == nil {
		return ""
	}
	return s.changes.rules.of()[profile]
}

// Judged writes down that the job j, which is at work, searched by these rules. They are read
// before the search: if they change while it runs, the title is searched for once too often, and
// not once too few.
func (s *Store) Judged(ctx context.Context, j Job, rules string) error {
	if rules == "" {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", rulesStep); err != nil || !ok {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET rules=? WHERE id=? AND status='running' AND owner_node=? AND rules<>?`, rules, j.ID, j.OwnerNode, rules)
	return err
}

// stoppedSQL are the titles that have no copy and whose last job j ended after its tries
// (lacksCopySQL), whatever was changed about them since: one that goes on and is not for what is
// wanted now ends at its next look, and another follows that has all its tries. A pick, a
// copy that is put back and a job whose history was full say so (reason, Job.Repairs), and are
// none of them.
var stoppedSQL = ` FROM keep_jobs j WHERE ` + stoppedJobsSQL + `
 AND NOT EXISTS(SELECT 1 FROM keep_jobs n WHERE n.keep_id=j.keep_id AND n.title_key=j.title_key AND n.id>j.id) AND ` + lacksCopySQL("")

// stoppedJob is the last job of such a title.
type stoppedJob struct {
	id, keep     int64
	adds         int
	exact        bool   // it was to put its release back (Job.Repairs)
	rules, today string // what it searched by, and what it would now; "" if not known
}

// stoppedNext is what follows for a title that has stopped.
type stoppedNext string

const (
	stoppedStays  stoppedNext = "stays"
	stoppedNote   stoppedNext = "note"    // the rules of today are written down for it, and no more
	stoppedGoesOn stoppedNext = "goes on" // with what it has tried
	stoppedAnew   stoppedNext = "anew"
)

// next is the one rule for that, with so many tries. Rules that were named in another way say
// nothing, as if there were none. Other rules come first: a title that went on with its old job
// would have had a search by them, and only the rest of its tries.
func (j stoppedJob) next(tries int) stoppedNext {
	switch {
	case j.today != "" && j.rules != j.today && rulesMark(j.rules) == rulesMark(j.today) && !j.exact:
		return stoppedAnew
	case j.adds < tries:
		return stoppedGoesOn
	case j.today != "" && j.rules != j.today:
		return stoppedNote
	}
	return stoppedStays
}

// rulesMark says how the name of rules was made, with its colon.
func rulesMark(rules string) string { return rules[:strings.Index(rules, ":")+1] }

// stopped are the titles that have stopped of which and is true, in the order of their jobs, the
// first of them if limit is not 0.
func (s *Store) stopped(ctx context.Context, today RulesToday, and string, limit int, args ...any) (out []stoppedJob, err error) {
	rules := `''`
	if today.others != "" {
		rules = `j.rules`
	}
	query := `SELECT j.id,j.keep_id,j.adds,j.kind,CASE WHEN j.kind='put-back' THEN j.resume_release ELSE '' END,` + rules + `,(SELECT k.profile FROM keep_titles k WHERE k.id=j.keep_id)` + stoppedSQL + and + ` ORDER BY j.id`
	if limit > 0 {
		query += ` LIMIT ` + strconv.Itoa(limit)
	}
	return out, s.each(ctx, query, func(rows *sql.Rows) error {
		var j stoppedJob
		var job Job
		var profile string
		if err := rows.Scan(&j.id, &j.keep, &j.adds, &job.Kind, &job.ResumeRelease, &j.rules, &profile); err != nil {
			return err
		}
		_, j.exact = job.Repairs()
		j.today = today.of[profile]
		out = append(out, j)
		return nil
	}, args...)
}

// RulesToday are the rules that a turn of the leader goes by from its beginning to its end
// (Store.RulesToday).
type RulesToday struct {
	// Known is false while an older server is up: then nobody's rules are known.
	Known  bool
	of     map[string]string // by profile
	mark   string
	others string // what stopped is asked for those whose rules are others, "" if nobody can say
	args   []any
}

// RulesToday asks which rules hold now, and whether every server that is up writes them down.
func (s *Store) RulesToday(ctx context.Context) (today RulesToday, err error) {
	set := s.changes.rules
	if set.of == nil {
		return RulesToday{Known: true}, nil
	}
	if ok, err := s.applied(ctx, "keep", rulesStep); err != nil || !ok {
		return RulesToday{}, err
	}
	if set.known != nil {
		if known, err := set.known(ctx); err != nil || !known {
			return RulesToday{}, err
		}
	}
	today = RulesToday{Known: true, of: set.of()}
	when := ""
	for _, profile := range slices.Sorted(maps.Keys(today.of)) {
		if rules := today.of[profile]; rules != "" {
			when, today.args, today.mark = when+` WHEN ? THEN ?`, append(today.args, profile, rules), rulesMark(rules)
		}
	}
	if when != "" {
		today.others = ` AND j.rules<>COALESCE((SELECT CASE k.profile` + when + ` END FROM keep_titles k WHERE k.id=j.keep_id),j.rules)`
	}
	return today, nil
}

// lockStopped locks those of the jobs, in their order, that are still such.
func (s *Store) lockStopped(ctx context.Context, jobs []int64) (still []int64, err error) {
	for part := range slices.Chunk(jobs, 256) {
		ids, err := s.lockIDs(ctx, `SELECT j.id`+stoppedSQL+` AND j.id IN (`+marks(len(part))+`)`, anys(part)...)
		if err != nil {
			return nil, err
		}
		still = append(still, ids...)
	}
	return still, nil
}

// noted writes down the rules of today for these jobs, and says for how many.
func (s *Store) noted(ctx context.Context, jobs ...stoppedJob) (n int64, err error) {
	of := map[string][]int64{}
	for _, j := range jobs {
		of[j.today] = append(of[j.today], j.id)
	}
	for _, today := range slices.Sorted(maps.Keys(of)) {
		ids := of[today]
		res, err := s.db.ExecContext(ctx, `UPDATE keep_jobs SET rules=? WHERE status='failed' AND id IN (`+marks(len(ids))+`)`, append([]any{today}, anys(ids)...)...)
		if err != nil {
			return n, err
		}
		wrote, err := res.RowsAffected()
		if n += wrote; err != nil {
			return n, err
		}
	}
	return n, nil
}

// OtherRules reports whether the rules of some stopped title are others today. For those whose
// rules nobody knows it first writes down the ones of today, so that the next change is one.
func (s *Store) OtherRules(ctx context.Context, today RulesToday) (some bool, err error) {
	if today.others == "" {
		return false, nil
	}
	const portion = 256
	unknown := today.others + ` AND substr(j.rules,1,` + strconv.Itoa(len(today.mark)) + `)<>?`
	for wrote := portion; wrote == portion; { // less was all of them, or somebody else is at them
		if wrote, err = s.fenced(ctx, func(st *Store) (int64, error) {
			jobs, err := st.stopped(ctx, today, unknown, portion, append(slices.Clone(today.args), today.mark)...)
			if err != nil {
				return 0, err
			}
			return st.noted(ctx, jobs...)
		}); err != nil {
			return false, err
		}
	}
	jobs, err := s.stopped(ctx, today, today.others, 1, today.args...)
	return len(jobs) > 0, err
}

// endedLate notes that the job j, which has just ended after its tries, searched by other rules
// than those of today: they changed while its last add was on its way, and whoever compared since
// did not see it (StoppedLate).
func (s *Store) endedLate(ctx context.Context, j Job) error {
	tx, ok := s.db.(*sql.Tx)
	if !ok || s.changes.rules.of == nil {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", rulesStep); err != nil || !ok {
		return err
	}
	var rules, profile string
	if err := tx.QueryRowContext(ctx, `SELECT j.rules,k.profile FROM keep_jobs j JOIN keep_titles k ON k.id=j.keep_id WHERE j.id=?`, j.ID).Scan(&rules, &profile); err != nil {
		return err
	}
	if today := s.Rules(profile); today != "" && rules != today {
		s.measure(tx, func(m *measures) { m.late = true })
	}
	return nil
}

// StoppedLate reports whether a title stopped, since it was asked last, whose rules were others
// already.
func (s *Store) StoppedLate() bool { return s.changes.late.Swap(false) }

// SearchChanged begins the search of the next stopped titles whose rules are others, as many as may
// wait now (rulesWaiting). more is false if there was none. at is when it can go on, zero for the
// next turn. One that nobody may search for by himself has only the rules of today written down.
func (w *Walks) SearchChanged(ctx context.Context, today RulesToday) (begun int, more bool, at time.Time, err error) {
	s := w.Service.Store
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return 0, true, time.Time{}, err
	}
	if !today.Known {
		return 0, true, now.Add(knownRetry), nil
	}
	if wants, err := s.walkWants(ctx, now); err != nil || wants {
		return 0, true, now.Add(walkRest), err
	}
	takes, why, until, err := w.Service.beginsNow(ctx, now)
	if err != nil || why != "" {
		return 0, true, until, err
	}
	waiting, err := s.inTheWay(ctx, takes, now, rulesWaiting, walkWaitingSQL)
	if err != nil || waiting >= rulesWaiting {
		return 0, true, now.Add(walkRest), err
	}
	if today.others == "" {
		return 0, false, time.Time{}, nil
	}
	// The episodes of a show that an import is not done with have their turn after that.
	open, err := s.importing(ctx)
	if err != nil {
		return 0, true, time.Time{}, err
	}
	shows, err := s.showIDs(ctx, open)
	if err != nil {
		return 0, true, time.Time{}, err
	}
	ofShows, args := ``, slices.Clone(today.args)
	if len(shows) > 0 {
		ofShows = ` AND NOT EXISTS(SELECT 1 FROM keep_titles k JOIN keep_reasons r ON r.keep_id=COALESCE(k.version_of,k.id) WHERE k.id=j.keep_id AND r.reason='` + ReasonMonitor + `' AND r.source IN (` + marks(len(shows)) + `))`
		for _, show := range shows {
			args = append(args, showReason(show).Source)
		}
	}
	jobs, err := s.stopped(ctx, today, today.others+ofShows, rulesWaiting-waiting, args...)
	if err != nil {
		return 0, true, time.Time{}, err
	}
	if len(jobs) == 0 && len(shows) > 0 {
		return 0, true, now.Add(walkRest), nil
	}
	busy := 0
	for _, j := range jobs {
		switch did, err := s.searchChanged(ctx, today, j); {
		case errors.Is(err, ErrBusy): // something is at work for it since it was read
			busy++
		case err != nil:
			return begun, true, time.Time{}, err
		case did:
			begun++
		}
	}
	if busy > 0 && busy == len(jobs) {
		at = now.Add(walkRest)
	}
	return begun, len(jobs) > 0, at, nil
}

// walkWants reports whether a list that a person began has a title at work or to begin, now or once
// there is room. One of which each title waits for a source does not.
func (s *Store) walkWants(ctx context.Context, now time.Time) (bool, error) {
	if ok, err := s.applied(ctx, "keep", walkStep); err != nil || !ok {
		return false, err
	}
	if list, err := s.walk(ctx, SearchMany); errors.Is(err, ErrNotFound) || err == nil && !list.Ended.IsZero() {
		return false, nil
	} else if err != nil {
		return false, err
	}
	for _, begun := range []bool{true, false} {
		if t, err := s.walkTitle(ctx, SearchMany, begun); err == nil && (begun || !t.due.After(now)) {
			return true, nil
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
	}
	return false, nil
}

// searchChanged begins the search for the title of the stopped job of, if its rules are still
// others and Ether may search for it by itself. In either case of has the rules of today then, and
// the new job has them from the start (addJob). ErrBusy leaves it as it is.
func (s *Store) searchChanged(ctx context.Context, today RulesToday, of stoppedJob) (did bool, err error) {
	_, err = s.fenced(ctx, func(st *Store) (int64, error) {
		did = false
		tx := st.db.(*sql.Tx)
		k, err := lockKeep(ctx, tx, of.keep)
		if errors.Is(err, ErrNotFound) {
			return 0, nil
		} else if err != nil {
			return 0, err
		}
		is, err := st.stopped(ctx, today, ` AND j.id=?`, 1, of.id)
		if err != nil || len(is) == 0 || is[0].today == "" || is[0].rules == is[0].today {
			return 0, err
		}
		if is[0].next(0) == stoppedAnew {
			may, err := st.searchesItself(ctx, k)
			if err != nil {
				return 0, err
			}
			if may {
				_, err = st.act(ctx, tx, k, ActionSearch, searchAsk{list: true, missing: true}, false, rulesBatch)
				if did = err == nil; errors.Is(err, ErrBusy) || err != nil && !refusesOne(err) {
					return 0, err
				}
			}
		}
		return st.noted(ctx, is[0])
	})
	if err == nil && did {
		s.wake(ctx)
	}
	return did, err
}

// searchesItself reports whether Ether searches for the copy that the title of k misses without
// anybody's press: it is wanted, and not only by a show that does nothing by itself (startable), and
// no strict pin says which release it has to be.
func (s *Store) searchesItself(ctx context.Context, k Keep) (bool, error) {
	if not, err := s.startable(ctx, []int64{k.ID}); err != nil || not[k.ID] != "" {
		return false, err
	}
	pinned, err := s.strictPin(ctx, k.TitleKey)
	return !pinned, err
}

// givenProfile hears that a title got another profile (OnProfile).
type givenProfile struct {
	heard  func()
	commit func(context.Context, *sql.Tx) error
}

// OnProfile adds functions that hear of titles that got another profile, not of profiles that were
// renamed or edited: commit in the transaction that does it, as those of OnChangeTx, and heard on
// this server after that, before the functions of OnChange. Either can be nil.
func (s *Store) OnProfile(heard func(), commit func(context.Context, *sql.Tx) error) (remove func()) {
	return subscribe(&s.changes.mu, &s.changes.given, givenProfile{heard, commit})
}

// gotProfile says that the transaction gives a title another profile.
func (s *Store) gotProfile(ctx context.Context) error {
	tx, ok := s.db.(*sql.Tx)
	if !ok {
		return nil // every caller has one
	}
	s.measure(tx, func(m *measures) { m.profile = true })
	s.changes.mu.Lock()
	fns := s.changes.given
	s.changes.mu.Unlock()
	for _, f := range fns {
		if f.commit != nil {
			if err := f.commit(ctx, tx); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *changeHook) heardProfile() {
	h.mu.Lock()
	fns := h.given
	h.mu.Unlock()
	for _, f := range fns {
		if f.heard != nil {
			f.heard()
		}
	}
}

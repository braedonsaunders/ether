package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Seasons gets kept shows the episodes they miss, one piece at a time (Next). It
// is of one term of the leader, and used by one goroutine.
type Seasons struct {
	Store *Store // the leader's (AsLeader)
	// Search is Service.SearchSeasonAuto with that store, Bind
	// match.Sources.BindEpisodes.
	Search func(ctx context.Context, show core.RatingKey, season int, seen int64, missing []MissingEpisode) (SeasonSearch, error)
	Bind   func(ctx context.Context, show int64, seen SeasonSeen, content string, keeps []int64) (map[int64]Filled, error)
	// Searchable reports whether the episode is one that a season search is made
	// for (resolver.KeepSeason).
	Searchable func(ctx context.Context, episode core.RatingKey) (bool, error)
	AddsOn     func() bool // some account takes an add
	// Takers are the credentials of the accounts that take adds and can be read,
	// nil: not known. While they are all full there is no lead (NoRoom).
	Takers func() []string
	// Sources reports whether some profile has a source of torrents; nil: yes. While none
	// has, a term looks at no season for that. What a season may ask is up to its titles'
	// profile (Store.SetSeasonSources).
	Sources func() bool
	// Known reports whether every live server knows ShowStep. While one does not,
	// nothing is done.
	Known func(context.Context) (bool, error)
	// Feeds, when set, are the household's feeds now, nil if it has none
	// (seasonfed.go).
	Feeds func() *Feeds
	// Better, when set, compares a release with the copy a title has, by the title's
	// profile (resolver.CompareForKeep). UpgradesKnown reports whether every live
	// server knows UpgradeStep (copyfed.go).
	Better        func(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error)
	UpgradesKnown func(context.Context) (bool, error)
	// BindBetter, when set, is match.Sources.BetterEpisodes with that store
	// (copypack.go).
	BindBetter func(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error)
	// OtherNumbers, when set, reports whether releases can number the episodes of a show
	// otherwise than their keys do. The numbers in a pack's name leave none out then.
	OtherNumbers func(ctx context.Context, show core.RatingKey) (bool, error)

	// One, when set, has the titles that miss their copy looked for at one source
	// (walkone.go).
	One *AtOne

	source bool // SourceAdded
	hints  seasonHints

	// What only this term knows. Without it a lead or a search is tried once more
	// than needed.
	begun    bool
	adds     bool     // as the last turn found it
	frozen   []string // the accounts that were
	served   map[core.RatingKey]int
	turns    int
	upgrades upgradeTurn
	packs    packTurns
	leaving  bool // titles are to be let go that have left their lists, as choose saw it

	importing map[core.RatingKey]bool // as choose found them (Store.importing)
}

const (
	// seasonLeads is how many leads are at work in the household at once.
	seasonLeads = 5
	// seasonListLeads is how many of them shows can have that only lists want, so
	// that people do not wait for the downloads of lists.
	seasonListLeads = 4
	// freshFor is how long a season with a new episode comes before the others.
	freshFor = 14 * 24 * time.Hour
	// seasonRetry is when a season is looked at again that could not be read or
	// written, seasonAgain when what was decided was out of date by then.
	seasonRetry = 10 * time.Minute
	seasonAgain = time.Minute
	// knownRetry is how soon it is asked again whether the older server is gone.
	knownRetry = 5 * time.Minute
)

// SourceAdded has the next turn search again for what no source could be asked for.
func (t *Seasons) SourceAdded() { t.source = true }

// Next does at most one piece of work: a look at a season and what follows from
// it. did says that this is written and that there may be more, also beside an
// error, which is told of and holds up no other season. Else wait is how long
// until the next one is due, zero for a change (OnChange).
func (t *Seasons) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := t.Store
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep, seasonJobStep, seasonTurnStep, roomStep, titleFedStep); err != nil || !ok {
		return false, 0, err
	}
	var some bool
	lists, err := t.One.any(ctx)
	if err != nil {
		return false, 0, err
	}
	q := `SELECT EXISTS(SELECT 1 FROM keep_seasons)`
	if t.BindBetter != nil {
		q += ` OR EXISTS(` + copyShowsSQL + `)`
	}
	if err := s.db.QueryRowContext(ctx, q, copyShowsArgs[:3*store.BoolInt(t.BindBetter != nil)]...).Scan(&some); err != nil || !some && !lists && t.feeds() == nil {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	var frozen []string
	if err := s.each(ctx, `SELECT account_fp FROM keep_account_freezes`, func(rows *sql.Rows) error {
		var fp string
		err := rows.Scan(&fp)
		frozen = append(frozen, fp)
		return err
	}); err != nil {
		return false, 0, err
	}
	if slices.ContainsFunc(t.frozen, func(fp string) bool { return !slices.Contains(frozen, fp) }) {
		if err := s.askAccounts(ctx); err != nil {
			return false, 0, err
		}
	}
	t.frozen = frozen
	if !t.begun && (t.Sources == nil || t.Sources()) {
		if err := s.askSources(ctx, now, false); err != nil {
			return false, 0, err
		}
	}
	if adds := t.AddsOn != nil && t.AddsOn(); !t.begun || adds != t.adds {
		// What waited for this goes on, or what waits for its turn has none.
		waits := []any{SeasonWaitsAddsOff, SeasonWaitsAddsOff}
		if !adds {
			waits = []any{SeasonWaitsLead, SeasonWaitsSearch}
		}
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			_, err := s.WithTx(tx).askWhere(ctx, now, `waits IN (?,?)`, waits...)
			return err
		}); err != nil {
			return false, 0, err
		}
		t.begun, t.adds = true, adds
	}
	if t.source {
		if err := s.askSources(ctx, now, true); err != nil {
			return false, 0, err
		}
		t.source = false
	}
	more, unheard := t.readHints(ctx, now)
	unheard = errors.Join(unheard, t.hintCopies(ctx, now), t.sweep(ctx, now))
	if ctx.Err() != nil {
		return false, 0, ctx.Err()
	}
	season, may, next, err := t.choose(ctx, now)
	if err != nil {
		return false, 0, errors.Join(err, unheard)
	}
	if !t.leaving && (season == nil || season.season == aCopy) {
		did, at, err := t.betterByPacks(ctx, now)
		if did || err != nil {
			return did, 0, errors.Join(err, unheard)
		}
		next = earliest(next, at)
	}
	if lists && !t.leaving && (season == nil || season.season == aCopy) {
		did, at, err := t.atOne(ctx, now)
		if did || err != nil {
			return did, max(0, at.Sub(now)), errors.Join(err, unheard)
		}
		next = earliest(next, at)
	}
	if season == nil {
		if again := t.hints.again; again.After(now) {
			next = earliest(next, again)
		}
		if at := t.hints.copiesAgain; at.After(now) {
			next = earliest(next, at)
		}
		if at := t.hints.sweepAt; at.After(now) && t.adds && t.feeds() != nil {
			next = earliest(next, at)
		}
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return more, wait, unheard
	}
	if t.Known != nil {
		if known, err := t.Known(ctx); err != nil || !known {
			return false, knownRetry, err
		}
	}
	if may == mayHint {
		t.hints.due[*season] = now.Add(seasonRetry) // unless it can be looked at
	}
	switch season.season {
	case aTitle:
		return true, 0, errors.Join(t.lookAtTitle(ctx, season.show, now), unheard)
	case aCopy:
		return true, 0, errors.Join(t.lookAtCopies(ctx, season.show, now), unheard)
	}
	did, err = t.look(ctx, *season, may)
	return did, 0, errors.Join(err, unheard)
}

// choose is the season whose turn it is, and what it may do: get a release, be
// searched, or neither. One with a lead that is over comes first, then those whose
// time has come, then those in line for a lead, then in turn one that a feed hinted
// at (mayHint), or a title that is kept by itself (aTitle), and one in line for a
// search, what people want before what only lists want. With nothing else to do it is a
// film or show whose copies a feed may have something better for (aCopy). Without one
// next is when to ask again.
//
// While titles are to be let go that have left their lists (Departures) the shows and
// titles that only lists want are passed over, for they can be among them. The turn of
// the jobs sees to those titles, and has the seasons asked again. So is a show that an
// import has just kept, until its copies are looked up (importing): nothing but its import
// does anything for it, and nothing else waits for it.
func (t *Seasons) choose(ctx context.Context, now time.Time) (season *seasonKey, may string, next time.Time, err error) {
	s := t.Store
	leaving, err := s.Departures(ctx)
	if err != nil {
		return nil, "", next, err
	}
	t.leaving = leaving
	t.importing, err = s.importing(ctx)
	if err != nil {
		return nil, "", next, err
	}
	leads, ofLists, ended, err := s.leading(ctx, now, leaving)
	if err != nil || ended != nil {
		return ended, "", next, err
	}
	var at sql.NullInt64
	var first seasonKey
	due := `SELECT look_at,show_key,season FROM keep_seasons WHERE look_at IS NOT NULL`
	if leaving {
		due += ` AND ` + seasonRankSQL + `=0`
	}
	var others string // than the shows of an import
	var not []any
	if len(t.importing) > 0 {
		not = anys(slices.Sorted(maps.Keys(t.importing)))
		others = ` AND show_key NOT IN (` + marks(len(not)) + `)`
		due += others
	}
	err = s.db.QueryRowContext(ctx, due+` ORDER BY look_at,show_key,season LIMIT 1`, not...).Scan(&at, &first.show, &first.season)
	switch next = fromMS(at.Int64); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, "", next, err
	case !next.After(now):
		return &first, "", next, nil
	}
	if !t.adds {
		return nil, "", next, nil
	}
	if leads < seasonLeads {
		if season, err := t.inLine(ctx, leadLineSQL, now, leaving || ofLists >= seasonListLeads); err != nil || season != nil {
			return season, SeasonWaitsLead, next, err
		}
	}
	if season, err = t.inLine(ctx, searchLineSQL, now, leaving); err != nil {
		return nil, "", next, err
	}
	if season != nil {
		until, err := s.paced(ctx, now)
		if err != nil {
			return nil, "", next, err
		}
		if until.After(now) {
			season, next = nil, earliest(next, until)
		}
	}
	var room time.Time // when an account has some again, zero for now
	var tries bool     // an add for a title that misses its copy is being tried
	if (t.feeds() != nil || t.One.found()) && (len(t.hints.due) > 0 || len(t.hints.tries) > 0) {
		// A hint can only put a season in line for a lead, or have a job try an add.
		// While there is no room it stays, and is taken once there is, whatever
		// makes it.
		full, err := s.FullAccounts(ctx, t.takers(), now)
		if err != nil {
			return nil, "", next, err
		}
		room = NoRoom(t.takers(), full)
		var again time.Time
		if tries, again, err = t.tries(ctx, room.IsZero(), now); err != nil {
			return nil, "", next, err
		}
		ofLists, err := t.ofLists(ctx, season)
		if err != nil {
			return nil, "", next, err
		}
		hinted, at := t.hints.hinted(now, ofLists, t.importing, leaving, !tries)
		if at = earliest(at, again); !room.IsZero() {
			hinted, at = nil, room
		}
		if hinted != nil && (season == nil || ofLists[season.show] && !ofLists[hinted.show] || ofLists[season.show] == ofLists[hinted.show] && !t.hints.turn) {
			t.hints.turn = true
			return hinted, mayHint, next, nil
		}
		next = earliest(next, at)
	}
	if season == nil {
		// A title with its copy has its turn once none that misses one waits for its own:
		// an add of one is being tried, or a season is in line though all leads are taken.
		if leaving || tries {
			return nil, "", next, nil
		}
		season, at, err := t.copyHint(ctx, room, now)
		if season != nil {
			var line bool
			if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(`+leadLineSQL+others+`)`, not...).Scan(&line); err != nil || line {
				return nil, "", next, err
			}
		}
		return season, mayHint, earliest(next, at), err
	}
	t.hints.turn = false
	return season, SeasonWaitsSearch, next, nil
}

// seasonRankSQL is the rank of a season's show (rankSQL): 1 if only lists want it.
// It is 0 for one that nobody wants, whose seasons have only to be told.
var seasonRankSQL = rankSQL(`(SELECT s.id FROM keep_titles s WHERE s.scope='show' AND s.slot='` + AutoSlot + `' AND s.title_key=keep_seasons.show_key)`)

// The two lines, each of its own index.
var (
	leadLineSQL   = `SELECT newest_at,show_key,season,` + seasonRankSQL + ` FROM keep_seasons WHERE waits='` + SeasonWaitsLead + `'`
	searchLineSQL = `SELECT newest_at,show_key,season,` + seasonRankSQL + ` FROM keep_seasons WHERE waits='` + SeasonWaitsSearch + `'`
)

// inLine is the first of the seasons that wait for their turn to get a release,
// or to be searched: those of shows that people want come before those only lists
// want, then those with an episode that came out not long ago, then one season of
// each show in turn, the newest first. They have no time of their own. people leaves
// out the shows only lists want.
func (t *Seasons) inLine(ctx context.Context, lineSQL string, now time.Time, people bool) (*seasonKey, error) {
	type turn struct {
		seasonKey
		newest time.Time
		rank   int
	}
	var line []turn
	if err := t.Store.each(ctx, lineSQL, func(rows *sql.Rows) error {
		var w turn
		var newest int64
		err := rows.Scan(&newest, &w.show, &w.season, &w.rank)
		w.newest = fromMS(newest)
		if (w.rank == 0 || !people) && !t.importing[w.show] {
			line = append(line, w)
		}
		return err
	}); err != nil || len(line) == 0 {
		return nil, err
	}
	old := func(w turn) int { return store.BoolInt(now.Sub(w.newest) >= freshFor) }
	first := slices.MinFunc(line, func(a, b turn) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(old(a), old(b)), cmp.Compare(t.served[a.show], t.served[b.show]), b.newest.Compare(a.newest),
			cmp.Compare(b.season, a.season), cmp.Compare(a.show, b.show))
	})
	return &first.seasonKey, nil
}

// leading is how many leads are at work, how many of them are of shows that only
// lists want, and a season that has one that is over.
// One that was put off is not, before its time. A lead that cannot be read counts
// as both: the look at its season says why, and puts it off. While leaving none is
// told of a show that only lists want.
func (s *Store) leading(ctx context.Context, now time.Time, leaving bool) (leads, ofLists int, ended *seasonKey, err error) {
	type season struct {
		seasonKey
		leads []seasonLead
		off   bool // it is not its time
		rank  int
	}
	var of []season
	if err := s.each(ctx, `SELECT show_key,season,leads,COALESCE(look_at,0),waits,`+seasonRankSQL+` FROM keep_seasons WHERE leads<>'' ORDER BY show_key,season`, func(rows *sql.Rows) error {
		var st season
		var raw, waits string
		var look int64
		err := rows.Scan(&st.show, &st.season, &raw, &look, &waits, &st.rank)
		st.leads, st.off = listOf[seasonLead](raw), waits == SeasonWaitsRetry && look > ms(now) || leaving && st.rank > 0
		of = append(of, st)
		return err
	}); err != nil {
		return 0, 0, nil, err
	}
	for _, st := range of {
		for _, l := range st.leads {
			on, err := s.leadAtWork(ctx, l)
			if on || err != nil {
				leads, ofLists = leads+1, ofLists+st.rank
			}
			if (!on || err != nil) && !st.off && ended == nil {
				ended = &st.seasonKey
			}
		}
	}
	return leads, ofLists, ended, nil
}

func (t *Seasons) takers() []string {
	if t.Takers == nil {
		return nil
	}
	return t.Takers()
}

// look looks at a season and does what comes next: a lead or a search only when
// it is the season's turn (may). For a hint it only puts the season in line for a
// lead, if there is a release now, and leaves it as it is otherwise. done says that
// it is written, or that the season is not as it was any more and is looked at
// again; a look that is cut off before leaves the season as it was.
func (t *Seasons) look(ctx context.Context, season seasonKey, may string) (done bool, err error) {
	s := t.Store
	st, f, show, err := s.lookAtSeason(ctx, season, t.adds, t.takers())
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, ErrNotFound):
		delete(t.hints.due, season)
		return true, nil // its row went meanwhile
	case err != nil && may == mayHint:
		return true, err // the hint stays (Next)
	case err != nil:
		later := t.putOff(ctx, season)
		return later == nil, errors.Join(err, later)
	}
	// failed is told of beside what is written, unless the season changed.
	write := func(at time.Time, waits string, failed error) (bool, error) {
		st.lookAt, st.waits = at, waits
		same := false
		err := s.WithLeaderTx(ctx, func(tx *sql.Tx) (err error) {
			same, err = s.WithTx(tx).writeSeason(ctx, st)
			return err
		})
		if err == nil && !same {
			failed = nil
		}
		return err == nil, errors.Join(failed, err)
	}
	step, asked, unread := t.withFed(ctx, st, show, &f, nextStep(f))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if may == mayHint {
		if !asked {
			// While there is no room (choose), or the season rests or is left to a
			// person, the hint stays. Else it is for nothing.
			switch delete(t.hints.due, season); {
			case f.paused.After(f.now):
				t.hints.due[season] = f.now
			case len(st.leads) == 0 && step.do == stepWait && step.at.After(f.now):
				t.hints.due[season] = step.at
			}
		} else if unread != nil {
			t.hints.hint(season, f.now.Add(seasonRetry)) // the rows were not read
		}
		if step.do == stepLead {
			return write(time.Time{}, SeasonWaitsLead, unread)
		}
		return true, unread
	}
	if step.do == stepSearch {
		unread = errors.Join(unread, t.finds(ctx, &f))
		step = nextStep(f)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if may != "" && step.waits == may {
		if t.served == nil {
			t.served = map[core.RatingKey]int{}
		}
		t.turns++
		t.served[season.show] = t.turns
	}
	switch step.do {
	case stepBind:
		if st.over {
			// First what the leads that are over said: the reading takes long, and
			// what comes of it counts only if nothing changed meanwhile.
			return write(f.now, "", nil)
		}
		got, failed := t.Bind(ctx, show.id, SeasonSeen{st.season, st.marks}, step.content, step.keeps)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		now, gone, err := s.stillMissing(ctx, f, step.keeps)
		if err != nil {
			return false, errors.Join(failed, err)
		}
		st.noteRead(step.content, step.keeps, f.missing, got, failed != nil, gone, now)
		return write(now, "", failed)
	case stepLead:
		if may != SeasonWaitsLead {
			return write(time.Time{}, SeasonWaitsLead, nil)
		}
		switch err := s.startLead(ctx, show.id, st, step); {
		case errors.Is(err, ErrStale):
			return write(f.now.Add(seasonAgain), "", nil)
		case errors.Is(err, ErrInvalidJob):
			st.send(step.content).Refused = true // no job can be made of it
			return write(f.now, "", err)
		default:
			return err == nil, err
		}
	case stepSearch:
		if may != SeasonWaitsSearch {
			return write(time.Time{}, SeasonWaitsSearch, nil)
		}
		return t.search(ctx, st, f, step.keeps, write)
	}
	return write(step.at, step.waits, unread)
}

// finds asks for each episode that a search is due for whether one can be made.
// One that cannot be read now is passed over.
func (t *Seasons) finds(ctx context.Context, f *seasonFacts) (unread error) {
	for i := range f.missing {
		e := &f.missing[i]
		if at, ok := e.wait.Next(); e.pinned || e.unserved || !ok || at.After(f.now) {
			continue
		}
		if _, known := t.Store.seasonSources(e.Profile); !known {
			e.find = findsLater // until it is moved, or a person chooses another one
			continue
		}
		switch ok, err := t.Searchable(ctx, e.TitleKey); {
		case err != nil:
			e.find, unread = findsLater, err
		case !ok:
			e.find = findsNot
		}
	}
	return unread
}

// search searches the season for keeps. A search that was made has the season
// looked at anew itself (finishSeason).
func (t *Seasons) search(ctx context.Context, st seasonState, f seasonFacts, keeps []int64, write func(time.Time, string, error) (bool, error)) (bool, error) {
	var missing []MissingEpisode
	for _, e := range f.missing {
		if slices.Contains(keeps, e.KeepID) && !slices.ContainsFunc(missing, func(m MissingEpisode) bool { return m.Key == e.TitleKey }) {
			missing = append(missing, MissingEpisode{Key: e.TitleKey, Out: e.wait.Out, Kept: e.wait.Kept})
		}
	}
	found, failed := t.Search(ctx, st.show, st.season, st.marks, missing)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now, err := t.Store.DatabaseTime(ctx)
	switch {
	case err != nil:
		return false, errors.Join(failed, err)
	case errors.Is(failed, ErrStale), errors.Is(failed, ErrNotFound): // changed since, or nobody is kept there
		return write(now.Add(seasonAgain), "", nil)
	case failed != nil:
		return write(now.Add(seasonRetry), SeasonWaitsRetry, failed)
	case found.Started:
		return true, nil // one that could ask nobody waits by itself (unaskedUntil)
	}
	// It was not its time: the household's, or somebody searched it meanwhile.
	if until, err := t.Store.paced(ctx, now); err != nil || until.After(now) {
		return write(time.Time{}, SeasonWaitsSearch, err)
	}
	at := now.Add(seasonAgain)
	if found.NotBefore.After(at) {
		at = found.NotBefore
	}
	return write(at, SeasonWaitsDue, nil)
}

// putOff has a season looked at later that could not be looked at.
func (t *Seasons) putOff(ctx context.Context, season seasonKey) error {
	return t.Store.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		s := t.Store.WithTx(tx)
		now, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = s.setSeasons(ctx, SeasonWaitsRetry, `look_at=?`, `show_key=? AND season=?`, ms(now.Add(seasonRetry)), season.show, season.season)
		return err
	})
}

// stillMissing are those of keeps that may not be bound any more as the look saw
// them, or were bound since, and the time now.
func (s *Store) stillMissing(ctx context.Context, f seasonFacts, keeps []int64) (now time.Time, gone []int64, err error) {
	if now, err = s.DatabaseTime(ctx); err != nil {
		return now, nil, err
	}
	vacant, err := s.Vacancies(ctx, keeps)
	for _, e := range f.missing {
		if slices.Contains(keeps, e.KeepID) && vacant[e.KeepID] != e.Vacancy {
			gone = append(gone, e.KeepID)
		}
	}
	return now, gone, err
}

// startLead makes the job of a lead and writes it down with its season, in one
// transaction. The season wants another look at once: others may miss episodes
// that this release is not for. ErrStale: the season, or the episode, is not as the
// look saw it, and nothing was done.
func (s *Store) startLead(ctx context.Context, show int64, st seasonState, step seasonMove) error {
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		step.pick.No = st.noes(step.content, at)
		j, err := in.startSeasonJob(ctx, tx, show, step.episode, step.pick)
		if err != nil {
			return err
		}
		st.leads = append(slices.Clone(st.leads), seasonLead{Job: j.ID, Content: step.content, Version: step.version, Keeps: step.keeps})
		st.lookAt, st.waits = at, ""
		if same, err := in.writeSeason(ctx, st); err != nil || !same {
			return cmp.Or(err, ErrStale)
		}
		return in.record(ctx, at, HistoryEvent{Title: st.show, Event: EventSeasonLead, Name: step.pick.Name, Size: step.pick.Size, Detail: HistoryDetail{Season: st.season}})
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

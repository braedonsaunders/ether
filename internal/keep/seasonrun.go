package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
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
	Search func(ctx context.Context, show core.RatingKey, season int, missing []MissingEpisode) (SeasonSearch, error)
	Bind   func(ctx context.Context, show int64, content string, keeps []int64) (map[int64]Filled, error)
	// Searchable reports whether the episode is one that a season search is made
	// for (resolver.KeepSeason).
	Searchable func(ctx context.Context, episode core.RatingKey) (bool, error)
	AddsOn     func() bool // some account takes an add
	// Known reports whether every live server knows ShowStep. While one does not,
	// nothing is done.
	Known func(context.Context) (bool, error)

	changed, source bool // AccountsChanged, SourceAdded

	// What only this term knows. Without it a lead or a search is tried once more
	// than needed.
	begun    bool
	adds     bool      // as the last turn found it
	accounts time.Time // when they were last changed
	noLeads  time.Time // until then no account takes anything
	noSearch time.Time // until then no source can be asked
	served   map[core.RatingKey]int
	turns    int
}

const (
	// seasonLeads is how many leads are at work in the household at once.
	seasonLeads = 5
	// leadsRest is how long no season gets a lead once one ended because no
	// account takes anything, and searchRest how long none is searched once a
	// search could ask nobody.
	leadsRest  = time.Hour
	searchRest = 10 * time.Minute
	// freshFor is how long a season with a new episode comes before the others.
	freshFor = 14 * 24 * time.Hour
	// seasonRetry is when a season is looked at again that could not be read or
	// written, seasonAgain when what was decided was out of date by then.
	seasonRetry = 10 * time.Minute
	seasonAgain = time.Minute
	// knownRetry is how soon it is asked again whether the older server is gone.
	knownRetry = 5 * time.Minute
)

// AccountsChanged has the next turn try again what no account took.
func (t *Seasons) AccountsChanged() { t.changed = true }

// SourceAdded has the next turn search again for what was searched for often
// enough, or could not be asked for.
func (t *Seasons) SourceAdded() { t.source = true }

// Next does at most one piece of work: a look at a season and what follows from
// it. did says that this is written and that there may be more, also beside an
// error, which is told of and holds up no other season. Else wait is how long
// until the next one is due, zero for a change (OnChange).
func (t *Seasons) Next(ctx context.Context) (did bool, wait time.Duration, err error) {
	s := t.Store
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep, seasonJobStep, seasonTurnStep); err != nil || !ok {
		return false, 0, err
	}
	var some bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM keep_seasons)`).Scan(&some); err != nil || !some {
		return false, 0, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return false, 0, err
	}
	adds := t.AddsOn != nil && t.AddsOn()
	if t.changed || !t.begun || adds != t.adds {
		// What waited for an account goes on, or what waits for its turn has none.
		waits := []any{SeasonWaitsAddsOff, SeasonWaitsAccount}
		if !adds {
			waits = []any{SeasonWaitsLead, SeasonWaitsSearch}
		}
		if err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).askWhere(ctx, now, `waits IN (?,?)`, waits...) }); err != nil {
			return false, 0, err
		}
		t.begun, t.adds = true, adds
		if t.changed {
			t.changed, t.accounts, t.noLeads = false, now, time.Time{}
		}
	}
	if t.source {
		if err := s.askSources(ctx, now); err != nil {
			return false, 0, err
		}
		t.source, t.noSearch = false, time.Time{}
	}
	season, may, next, err := t.choose(ctx, now)
	if err != nil {
		return false, 0, err
	}
	if season == nil {
		if !next.IsZero() {
			wait = max(next.Sub(now), time.Millisecond)
		}
		return false, wait, nil
	}
	if t.Known != nil {
		if known, err := t.Known(ctx); err != nil || !known {
			return false, knownRetry, err
		}
	}
	did, err = t.look(ctx, *season, may)
	return did, 0, err
}

// choose is the season whose turn it is, and what it may do: get a release, be
// searched, or neither. One with a lead that is over comes first, then those whose
// time has come, then those in line. Without one next is when to ask again.
func (t *Seasons) choose(ctx context.Context, now time.Time) (season *seasonKey, may string, next time.Time, err error) {
	s := t.Store
	leads, ended, err := s.leading(ctx, now)
	if err != nil || ended != nil {
		return ended, "", next, err
	}
	var at sql.NullInt64
	var first seasonKey
	err = s.db.QueryRowContext(ctx, `SELECT look_at,show_key,season FROM keep_seasons WHERE look_at IS NOT NULL ORDER BY look_at,show_key,season LIMIT 1`).Scan(&at, &first.show, &first.season)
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
		if t.noLeads.After(now) {
			next = earliest(next, t.noLeads)
		} else if season, err := t.inLine(ctx, SeasonWaitsLead, now); err != nil || season != nil {
			return season, SeasonWaitsLead, next, err
		}
	}
	if season, err = t.inLine(ctx, SeasonWaitsSearch, now); err != nil || season == nil {
		return nil, "", next, err
	}
	until, err := s.paced(ctx, now)
	if t.noSearch.After(until) {
		until = t.noSearch
	}
	if err != nil || until.After(now) {
		return nil, "", earliest(next, until), err
	}
	return season, SeasonWaitsSearch, next, nil
}

// inLine is the first of the seasons that wait for their turn to get a release,
// or to be searched: those with an episode that came out not long ago come first,
// then one season of each show in turn, the newest first. They have no time of
// their own.
func (t *Seasons) inLine(ctx context.Context, waits string, now time.Time) (*seasonKey, error) {
	type turn struct {
		seasonKey
		newest time.Time
	}
	var line []turn
	if err := t.Store.each(ctx, `SELECT show_key,season,newest_at FROM keep_seasons WHERE waits=? AND look_at IS NULL`, func(rows *sql.Rows) error {
		var w turn
		var newest int64
		err := rows.Scan(&w.show, &w.season, &newest)
		w.newest = fromMS(newest)
		line = append(line, w)
		return err
	}, waits); err != nil || len(line) == 0 {
		return nil, err
	}
	old := func(w turn) int { return store.BoolInt(now.Sub(w.newest) >= freshFor) }
	first := slices.MinFunc(line, func(a, b turn) int {
		return cmp.Or(cmp.Compare(old(a), old(b)), cmp.Compare(t.served[a.show], t.served[b.show]), b.newest.Compare(a.newest),
			cmp.Compare(b.season, a.season), cmp.Compare(a.show, b.show))
	})
	return &first.seasonKey, nil
}

// leading is how many leads are at work, and a season that has one that is over.
func (s *Store) leading(ctx context.Context, now time.Time) (leads int, ended *seasonKey, err error) {
	var of []seasonState
	if err := s.each(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE leads<>'' ORDER BY show_key,season`, func(rows *sql.Rows) error {
		st, err := scanSeason(rows)
		of = append(of, st)
		return err
	}); err != nil {
		return 0, nil, err
	}
	for _, st := range of {
		had := len(st.leads)
		if err := s.settleLeads(ctx, &st, now); err != nil {
			return 0, nil, err
		}
		if leads += len(st.leads); len(st.leads) < had && ended == nil {
			ended = &st.seasonKey
		}
	}
	return leads, ended, nil
}

// look looks at a season and does what comes next: a lead or a search only when
// it is the season's turn (may). done says that it is written; a look that is cut
// off before leaves the season as it was.
func (t *Seasons) look(ctx context.Context, season seasonKey, may string) (done bool, err error) {
	s := t.Store
	st, f, show, err := s.lookAtSeason(ctx, season, t.adds, t.accounts)
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case errors.Is(err, ErrNotFound):
		return true, nil // its row went meanwhile
	case err != nil:
		later := t.putOff(ctx, season)
		return later == nil, errors.Join(err, later)
	}
	for _, r := range f.tried {
		if r.Accounts && r.At == ms(f.now) { // a lead's end just now
			t.noLeads = f.now.Add(leadsRest)
		}
	}
	// failed is told of beside what is written, events are for the show's history.
	write := func(at time.Time, waits string, failed error, events ...HistoryEvent) (bool, error) {
		st.lookAt, st.waits = at, waits
		err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
			in := s.WithTx(tx)
			if err := in.writeSeason(ctx, st); err != nil || len(events) == 0 {
				return err
			}
			return in.recordNow(ctx, events...)
		})
		return err == nil, errors.Join(failed, err)
	}
	step := nextStep(f)
	if may != "" && step.waits == may {
		if t.served == nil {
			t.served = map[core.RatingKey]int{}
		}
		t.turns++
		t.served[season.show] = t.turns
	}
	switch step.do {
	case stepBind:
		got, failed := t.Bind(ctx, show.id, step.content, step.keeps)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		now, gone, err := s.stillMissing(ctx, f, step.keeps)
		if err != nil {
			return false, errors.Join(failed, err)
		}
		st.read(step.content, step.keeps, got, failed != nil, gone, now)
		return write(now, "", failed)
	case stepLead:
		if may != SeasonWaitsLead {
			return write(time.Time{}, SeasonWaitsLead, nil)
		}
		switch err := s.startLead(ctx, show.id, st, step); {
		case errors.Is(err, ErrStale):
			return write(f.now.Add(seasonAgain), "", nil)
		case errors.Is(err, ErrInvalidJob):
			st.about(step.content, f.now).End = EndRelease // no job can be made of it
			return write(f.now, "", err)
		default:
			return err == nil, err
		}
	case stepSearch:
		if may != SeasonWaitsSearch {
			return write(time.Time{}, SeasonWaitsSearch, nil)
		}
		return t.search(ctx, st.seasonKey, f, write)
	}
	return write(step.at, step.waits, nil)
}

func (t *Seasons) search(ctx context.Context, season seasonKey, f seasonFacts, write func(time.Time, string, error, ...HistoryEvent) (bool, error)) (bool, error) {
	var missing []MissingEpisode
	for _, e := range f.missing {
		if !e.pinned {
			missing = append(missing, MissingEpisode{Key: e.TitleKey, Out: e.wait.Out, Kept: e.wait.Kept})
		}
	}
	if ok, err := t.Searchable(ctx, missing[0].Key); err != nil {
		return write(f.now.Add(seasonRetry), SeasonWaitsDue, err)
	} else if !ok {
		return write(time.Time{}, SeasonWaitsNothing, nil)
	}
	found, failed := t.Search(ctx, season.show, season.season, missing)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now, err := t.Store.DatabaseTime(ctx)
	switch {
	case err != nil:
		return false, errors.Join(failed, err)
	case errors.Is(failed, ErrNotFound): // nobody is kept there any more
		return write(now.Add(seasonRetry), SeasonWaitsDue, nil)
	case failed != nil:
		return write(now.Add(seasonRetry), SeasonWaitsDue, failed)
	case found.Started:
		if found.Outcome == SeasonUnasked {
			t.noSearch = now.Add(searchRest)
		}
		// The season goes by what it found.
		return write(now, "", nil, HistoryEvent{Title: season.show, Event: EventSeasonSearched, Result: found.Outcome, Detail: HistoryDetail{Season: season.season}})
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
		now, err := t.Store.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE keep_seasons SET look_at=?,waits=? WHERE show_key=? AND season=?`, ms(now.Add(seasonRetry)), SeasonWaitsDue, season.show, season.season)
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
// that this release is not for.
func (s *Store) startLead(ctx context.Context, show int64, st seasonState, step seasonMove) error {
	err := s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		j, err := in.startSeasonJob(ctx, tx, show, step.episode, "", step.pick)
		if err != nil {
			return err
		}
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		st.leads = append(slices.Clone(st.leads), seasonLead{Job: j.ID, Content: step.content, Keeps: step.keeps, Made: ms(at)})
		st.lookAt, st.waits = at, ""
		if err := in.writeSeason(ctx, st); err != nil {
			return err
		}
		return in.record(ctx, at, HistoryEvent{Title: st.show, Event: EventSeasonLead, Name: step.pick.Name, Size: step.pick.Size, Detail: HistoryDetail{Season: st.season}})
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The season search nobody asked for: SearchSeason's search, store and ranking
// (seasons.go), for the episodes of a season that are missing, with few
// requests (core.WithFewRequests) and never at a person's cost. It does not
// start while a person's search runs or rests, nor while a list a person's
// search made can be picked from, because a search that finds something
// replaces the lists of the whole season. A person's press is not held back by
// its rest, and waits for it only while it runs.

const (
	// seasonAutoStep is the keep version that adds what is said of searches in
	// the background. Until then a press works as before and there are none.
	seasonAutoStep = 38
	// seasonPace is the time between the starts of two of them, of any season. It
	// is longer than seasonDeadline, so one runs at a time.
	seasonPace = 2 * time.Minute
	// maxSeasonTries searches in a row that rank an episode with no source's
	// answer count as one that did.
	maxSeasonTries = 7
	// unaskedFor is how long a season waits at most when no source could be
	// asked, and unaskedHeld when one can be later and does not say when.
	unaskedFor  = 24 * time.Hour
	unaskedHeld = time.Hour
	// automaticPoll is how often a press looks whether one has ended.
	automaticPoll = 250 * time.Millisecond
)

func init() {
	// Of an episode: searches is how many searches that a source answered
	// ranked it, a person's too, and searched_at when the last did; tries is how
	// many in the background began for it since without such an answer, and
	// tried_at when the last did. tries is raised with the start, so a search
	// that a server did not finish counts.
	//
	// Of a season: auto_search_id is the last one in the background, the same as
	// search_id while it is the last of all; unasked_until is until when it is not
	// searched because no source could be asked by the last one. When that one
	// began, and when a person's search made the season's lists, is there since
	// keep/31.
	store.Register("keep", seasonAutoStep, `
ALTER TABLE keep_season_candidates ADD COLUMN searches INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN searched_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tried_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_searches ADD COLUMN auto_search_id TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_season_searches ADD COLUMN unasked_until BIGINT NOT NULL DEFAULT 0;
`)
}

// SeasonWait is what decides when a missing episode is searched for next.
type SeasonWait struct {
	Out  time.Time // since when it is out, or known to be; zero while it is not
	Kept time.Time
	// Searches ranked it with a source's answer, the last at Searched; since
	// then Tries began without one, the last at Tried.
	Searches int
	Searched time.Time
	Tries    int
	Tried    time.Time
	// Unasked is until when no source can be asked, as the last search found.
	// That one is not counted.
	Unasked time.Time
}

// settled counts maxSeasonTries without an answer as one search with one.
func (w SeasonWait) settled() SeasonWait {
	if w.Tries >= maxSeasonTries {
		w.Searches, w.Searched, w.Tries, w.Tried = w.Searches+1, w.Tried, 0, time.Time{}
	}
	return w
}

// Next is when a search in the background is due for the episode: when it was
// kept if it was out by then, else a day after it is out; then 3 and 4 days
// after the search before. One that no source answered is repeated after an
// hour, then six, then daily, and one that could ask nobody when the first
// source can be asked again (Unasked). False when there is none any more.
func (w SeasonWait) Next() (time.Time, bool) {
	if w = w.settled(); w.Out.IsZero() {
		return time.Time{}, false
	}
	const day = 24 * time.Hour
	at := w.Kept
	if w.Out.After(w.Kept) {
		at = w.Out.Add(day)
	}
	var after time.Time
	switch w.Searches {
	case 0:
	case 1:
		after = w.Searched.Add(3 * day)
	case 2:
		after = w.Searched.Add(4 * day)
	default:
		return time.Time{}, false
	}
	switch w.Tries {
	case 0:
	case 1:
		after = w.Tried.Add(time.Hour)
	case 2:
		after = w.Tried.Add(6 * time.Hour)
	default:
		after = w.Tried.Add(day)
	}
	for _, t := range []time.Time{after, w.Unasked} {
		if t.After(at) {
			at = t
		}
	}
	return at, true
}

// What became of a season search in the background.
const (
	SeasonAnswered   = "answered"   // at least one source answered
	SeasonUnanswered = "unanswered" // none did
	SeasonUnasked    = "unasked"    // none could be asked (Why)
)

// UnaskedNoSource is why no source could be asked when none refused: there is
// none that is switched on, takes what Keep can add and knows the title.
const UnaskedNoSource = "no-source"

// SeasonSearch is what a season search in the background did.
type SeasonSearch struct {
	// Started is false when it was not its time. NotBefore is when to ask
	// again, then and when no source could be asked.
	Started   bool
	NotBefore time.Time
	Outcome   string
	// Why has the kinds of the sources' refusals (core's KeepCoverage), and
	// UnaskedNoSource when none could be asked and none refused.
	Why []string
	// Ranked are the missing episodes the search was ranked for, with a list or
	// with nothing found; NotRanked are the others.
	Ranked, NotRanked []core.RatingKey
}

// SearchSeasonAuto searches a season in the background for its missing
// episodes, those that waited longest first, maxSeasonEpisodes at most; of
// equals the first named. The caller leads (Store.AsLeader), asks for one
// season at a time and only when one of the episodes is due
// (SeasonWait.Next). What a search did not find is no error.
func (s Service) SearchSeasonAuto(ctx context.Context, show core.RatingKey, number int, missing []core.RatingKey) (SeasonSearch, error) {
	if s.ReviewSeason == nil || s.Season == nil || s.CatalogTitle == nil {
		return SeasonSearch{}, ErrSearchFailed
	}
	if ok, err := s.Store.applied(ctx, "keep", 22, seasonStep, seasonAutoStep); err != nil || !ok {
		return SeasonSearch{}, cmp.Or(err, ErrPending)
	}
	ctx, done, ok := s.enter(ctx)
	if !ok {
		return SeasonSearch{}, ErrClosing
	}
	defer done()
	ctx, stop := context.WithTimeout(ctx, seasonDeadline)
	defer stop()
	season := seasonKey{show, number}
	numbers, err := s.numbers(ctx, show)
	if err != nil {
		return SeasonSearch{}, err
	}
	auto := &automaticStart{missing: missing}
	id := rand.Text()
	_, reserved, err := s.Store.startSeason(ctx, season, id, nil, numbers, auto)
	if err != nil || !reserved {
		return SeasonSearch{NotBefore: auto.notBefore, NotRanked: missing}, err
	}
	out := SeasonSearch{Started: true, Outcome: SeasonUnanswered}
	episodes := s.rankedEpisodes(ctx, season, nil, auto.chosen)
	if len(episodes) == 0 {
		err = s.Store.endSeason(ctx, season, id, nil)
	} else {
		var answers *core.SourceAnswers
		var ranked bool
		answers, ranked, err = s.runSeason(ctx, season, id, episodes, true)
		out.Why = answers.Refusals()
		if unasked, held, until := answers.Unasked(); unasked && ranked {
			out.Outcome = SeasonUnasked
			if len(out.Why) == 0 && !held {
				out.Why = []string{UnaskedNoSource}
			}
			var end error
			if out.NotBefore, end = s.Store.endUnasked(ctx, season, id, auto, held, until); end != nil {
				err = end
			}
		} else if answers.Answered() {
			out.Outcome = SeasonAnswered
		}
	}
	for _, key := range missing {
		if slices.ContainsFunc(episodes, func(e seasonEpisode) bool { return e.counted && e.keep.TitleKey == key }) {
			out.Ranked = append(out.Ranked, key)
		} else {
			out.NotRanked = append(out.NotRanked, key)
		}
	}
	if errors.Is(err, ErrSearchFailed) || errors.Is(err, ErrPinned) {
		err = nil // the outcome says it
	}
	return out, err
}

// automaticStart is what startSeason needs and says of a search in the
// background.
type automaticStart struct {
	missing   []core.RatingKey
	chosen    []seasonEpisode               // to be ranked
	before    map[core.RatingKey]SeasonWait // theirs, before this start
	notBefore time.Time                     // of a start that was refused
}

// seasonStarts is when a season was last searched, and for whom.
type seasonStarts struct {
	state, id, automatic string
	started, forPerson   int64
}

// isAutomatic reports whether the last search was one in the background.
func (q seasonStarts) isAutomatic() bool { return q.id != "" && q.automatic == q.id }

// runs reports whether the last search still does. One of a server that
// stopped has ended with its deadline.
func (q seasonStarts) runs(now time.Time) bool {
	age := now.Sub(fromMS(q.started))
	return q.state == SeasonSearching && age >= 0 && age < seasonDeadline
}

// free is until when the season's searches keep one in the background from
// starting, zero when they do not.
func (q seasonStarts) free(now time.Time) (until time.Time) {
	hold := func(from int64, d time.Duration) {
		if at := fromMS(from); from != 0 && !now.Before(at) && now.Before(at.Add(d)) && at.Add(d).After(until) {
			until = at.Add(d)
		}
	}
	if q.runs(now) {
		hold(q.started, seasonDeadline)
	}
	if !q.isAutomatic() {
		hold(q.started, seasonRest)
	}
	hold(q.forPerson, candidateWindow)
	return until
}

// seasonStarts reads the season's row; empty before its first search or before
// the step.
func (s *Store) seasonStarts(ctx context.Context, season seasonKey) (q seasonStarts, err error) {
	if ok, err := s.applied(ctx, "keep", seasonAutoStep); err != nil || !ok {
		return q, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT state,search_id,auto_search_id,started_at,person_listed_at FROM keep_season_searches WHERE show_key=? AND season=?`,
		season.show, season.season).Scan(&q.state, &q.id, &q.automatic, &q.started, &q.forPerson)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return q, err
}

// automaticRuns reports whether a search in the background runs for the season.
func (s *Store) automaticRuns(ctx context.Context, season seasonKey) (bool, error) {
	q, err := s.seasonStarts(ctx, season)
	if err != nil || !q.isAutomatic() {
		return false, err
	}
	now, err := s.DatabaseTime(ctx)
	return err == nil && q.runs(now), err
}

// afterAutomatic returns when no search in the background runs for the season,
// on any node, or after the time one can take.
func (s *Store) afterAutomatic(ctx context.Context, season seasonKey) error {
	ctx, stop := context.WithTimeout(ctx, seasonDeadline)
	defer stop()
	for {
		if runs, err := s.automaticRuns(ctx, season); err != nil || !runs {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: another search of the season did not end", ErrSearchFailed)
		case <-time.After(automaticPoll):
		}
	}
}

const lastAutomaticSQL = `SELECT COALESCE(MAX(auto_started_at),0) FROM keep_season_searches WHERE auto_started_at>0 AND auto_started_at<=?`

// paced is until when the household's last search in the background keeps
// another from starting, zero when it does not.
func (s *Store) paced(ctx context.Context, now time.Time) (time.Time, error) {
	var last int64
	if err := s.db.QueryRowContext(ctx, lastAutomaticSQL, ms(now)).Scan(&last); err != nil {
		return time.Time{}, err
	}
	if until := fromMS(last).Add(seasonPace); last != 0 && now.Before(until) {
		return until, nil
	}
	return time.Time{}, nil
}

// SeasonWaits is what the searches of a season so far say of its kept episodes,
// without Out and Kept. One that was part of none is missing.
func (s *Store) SeasonWaits(ctx context.Context, show core.RatingKey, number int) (map[core.RatingKey]SeasonWait, error) {
	out := map[core.RatingKey]SeasonWait{}
	err := s.each(ctx, `SELECT c.title_key,c.searches,c.searched_at,c.tries,c.tried_at,q.unasked_until FROM keep_season_candidates c
 JOIN keep_season_searches q ON q.show_key=c.show_key AND q.season=c.season WHERE c.show_key=? AND c.season=?`, func(rows *sql.Rows) error {
		var key core.RatingKey
		var w SeasonWait
		var searched, tried, unasked int64
		err := rows.Scan(&key, &w.Searches, &searched, &w.Tries, &tried, &unasked)
		w.Searched, w.Tried, w.Unasked = fromMS(searched), fromMS(tried), fromMS(unasked)
		out[key] = w
		return err
	}, show, number)
	return out, err
}

// chooseWaiting chooses those of the missing episodes that a search in the
// background is ranked for, and counts its start for them.
func (s *Store) chooseWaiting(ctx context.Context, season seasonKey, auto *automaticStart, kept []seasonEpisode, start time.Time) error {
	waits, err := s.SeasonWaits(ctx, season.show, season.season)
	if err != nil {
		return err
	}
	for _, key := range auto.missing {
		if i := slices.IndexFunc(kept, func(e seasonEpisode) bool { return e.keep.TitleKey == key }); i >= 0 {
			auto.chosen = append(auto.chosen, kept[i])
		}
	}
	last := func(e seasonEpisode) time.Time {
		w := waits[e.keep.TitleKey]
		if w.Tried.After(w.Searched) {
			return w.Tried
		}
		return w.Searched
	}
	slices.SortStableFunc(auto.chosen, func(a, b seasonEpisode) int { return last(a).Compare(last(b)) })
	auto.chosen = auto.chosen[:min(len(auto.chosen), maxSeasonEpisodes)]
	auto.before = map[core.RatingKey]SeasonWait{}
	for _, e := range auto.chosen {
		w := waits[e.keep.TitleKey].settled()
		auto.before[e.keep.TitleKey] = w
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=?,searched_at=?,tries=?,tried_at=? WHERE keep_id=? AND title_key=?`,
			w.Searches, ms(w.Searched), w.Tries+1, ms(start), e.keep.ID, e.keep.TitleKey); err != nil {
			return err
		}
	}
	return nil
}

// endUnasked takes back what the start of search id counted, because it could
// ask no source, and says until when none can be asked: until, a time of a
// source's, at the latest after unaskedFor. The start keeps its place in the
// household's pace: each search still reads the accounts.
func (s *Store) endUnasked(ctx context.Context, season seasonKey, id string, auto *automaticStart, held bool, until time.Time) (time.Time, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now, err := s.WithTx(tx).DatabaseTime(ctx)
		if err != nil {
			return err
		}
		switch most := now.Add(unaskedFor); {
		case held && until.IsZero():
			until = now.Add(unaskedHeld)
		case !held || until.After(most):
			until = most
		}
		if n, err := changedRows(tx.ExecContext(ctx, `UPDATE keep_season_searches SET unasked_until=? WHERE show_key=? AND season=? AND search_id=?`, ms(until), season.show, season.season, id)); err != nil || n == 0 {
			return err
		}
		for _, e := range auto.chosen {
			w := auto.before[e.keep.TitleKey]
			if _, err := tx.ExecContext(ctx, `UPDATE keep_season_candidates SET tries=?,tried_at=? WHERE keep_id=? AND title_key=? AND show_key=? AND season=?`,
				w.Tries, ms(w.Tried), e.keep.ID, e.keep.TitleKey, season.show, season.season); err != nil {
				return err
			}
		}
		return nil
	})
	return until, err
}

// countSearch counts an answered search for the episodes it ranked.
func (s *Store) countSearch(ctx context.Context, season seasonKey, episodes []seasonEpisode, at time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonAutoStep); err != nil || !ok {
		return err
	}
	for _, e := range episodes {
		if !e.counted {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=searches+1,searched_at=?,tries=0,tried_at=0 WHERE keep_id=? AND title_key=? AND show_key=? AND season=?`,
			ms(at), e.keep.ID, e.keep.TitleKey, season.show, season.season); err != nil {
			return err
		}
	}
	return nil
}

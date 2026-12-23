package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The season search nobody asked for: SearchSeason's search, store and ranking
// (seasons.go), for the episodes of a season that are missing and due, with few
// requests (core.WithFewRequests) and never at a person's cost. It does not
// start while a person's search runs or rests, nor while a list a person's
// search made can be picked from, because a search that finds something
// replaces the lists of the whole season. A person's press takes its place at
// any time: it then finds itself replaced when it ends, and stores nothing.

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
)

func init() {
	// Of an episode: searches is how many searches that a source answered
	// ranked it, a person's too, and searched_at when the last did; tries is how
	// many in the background began for it since without such an answer, and
	// tried_at when the last did. tries is raised with the start, so a search
	// that a server did not finish counts.
	//
	// Of a season: automatic says that its last search was one in the background;
	// unasked_until is until when it is not searched because no source could be
	// asked by the last one. When the last of those began, and when a person's
	// search made the season's lists, is there since keep/31.
	store.Register("keep", seasonAutoStep, `
ALTER TABLE keep_season_candidates ADD COLUMN searches INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN searched_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tries INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_season_candidates ADD COLUMN tried_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE keep_season_searches ADD COLUMN automatic INTEGER NOT NULL DEFAULT 0;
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

// Next is when a search in the background is due for the episode, the latest of
// these: when it was kept if it was out by then, else a day after it is out; then 3 and 4 days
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
	var retry time.Time
	switch w.Tries {
	case 0:
	case 1:
		retry = w.Tried.Add(time.Hour)
	case 2:
		retry = w.Tried.Add(6 * time.Hour)
	default:
		retry = w.Tried.Add(day)
	}
	var again time.Time
	switch w.Searches {
	case 0:
	case 1:
		again = w.Searched.Add(3 * day)
	case 2:
		again = w.Searched.Add(4 * day)
	default:
		return time.Time{}, false
	}
	for _, t := range []time.Time{again, retry, w.Unasked} {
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

// MissingEpisode is an episode a season is searched for: out since Out, or known
// to be (zero while it is not), and kept since Kept.
type MissingEpisode struct {
	Key       core.RatingKey
	Out, Kept time.Time
}

// SeasonSearch is what a season search in the background did.
type SeasonSearch struct {
	// Started is false when it was not its time. NotBefore is when to ask
	// again, then and when no source could be asked; zero then is never.
	Started   bool
	NotBefore time.Time
	Outcome   string
	// Why has the kinds of the sources' refusals (core's KeepCoverage), and
	// UnaskedNoSource when none could be asked and none refused.
	Why []string
	// Ranked are the missing episodes the search was ranked for, with a list or
	// with nothing found, whether a source answered (Outcome) or not; NotRanked
	// are the others.
	Ranked, NotRanked []core.RatingKey
}

// SearchSeasonAuto searches a season in the background for those of its missing
// episodes that are due (SeasonWait.Next), maxSeasonEpisodes at most, those due
// longest first. The caller leads (Store.AsLeader) and asks for one season at a
// time. What a search did not find is no error.
func (s Service) SearchSeasonAuto(ctx context.Context, show core.RatingKey, number int, missing []MissingEpisode) (SeasonSearch, error) {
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
		out := SeasonSearch{NotBefore: auto.notBefore}
		for _, m := range missing {
			out.NotRanked = append(out.NotRanked, m.Key)
		}
		return out, err
	}
	out := SeasonSearch{Started: true, Outcome: SeasonUnanswered}
	episodes := s.rankedEpisodes(ctx, season, nil, auto.chosen)
	if len(episodes) == 0 {
		err = s.Store.endSeason(ctx, season, id, nil)
	} else {
		var answers *core.SourceAnswers
		answers, _, err = s.runSeason(ctx, season, id, episodes, true)
		out.Why = answers.Refusals()
		reached := slices.ContainsFunc(episodes, func(e seasonEpisode) bool { return e.reached })
		if unasked, held, until := answers.Unasked(); unasked && reached {
			out.Outcome = SeasonUnasked
			if len(out.Why) == 0 && !held {
				out.Why = []string{UnaskedNoSource}
			}
			var end error
			out.NotBefore, end = s.Store.endUnasked(ctx, season, id, auto, held, until)
			err = errors.Join(err, end)
		} else if answers.Answered() {
			out.Outcome = SeasonAnswered
		}
	}
	reached := map[core.RatingKey]bool{}
	for _, e := range episodes {
		reached[e.keep.TitleKey] = e.reached
	}
	for _, m := range missing {
		if reached[m.Key] {
			out.Ranked = append(out.Ranked, m.Key)
		} else {
			out.NotRanked = append(out.NotRanked, m.Key)
		}
	}
	return out, err
}

// automaticStart is what startSeason needs and says of a search in the
// background.
type automaticStart struct {
	missing   []MissingEpisode
	chosen    []seasonEpisode               // to be ranked
	before    map[core.RatingKey]SeasonWait // theirs, before this start
	notBefore time.Time                     // of a start that was refused
}

// seasonStarts is when a season was last searched, and for whom.
type seasonStarts struct {
	state              string
	automatic          bool // the last search was one in the background
	started, forPerson int64
}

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
	if !q.automatic {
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
	err = s.db.QueryRowContext(ctx, `SELECT state,automatic,started_at,person_listed_at FROM keep_season_searches WHERE show_key=? AND season=?`,
		season.show, season.season).Scan(&q.state, &q.automatic, &q.started, &q.forPerson)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return q, err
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

// chooseDue chooses those of the missing episodes that a search that starts now
// is ranked for. Without one it says when the first is due.
func (s *Store) chooseDue(ctx context.Context, season seasonKey, auto *automaticStart, kept []seasonEpisode, now time.Time) (bool, error) {
	waits, err := s.SeasonWaits(ctx, season.show, season.season)
	if err != nil {
		return false, err
	}
	at := make(map[core.RatingKey]seasonEpisode, len(kept))
	for _, e := range kept {
		at[e.keep.TitleKey] = e
	}
	due := map[core.RatingKey]time.Time{}
	auto.before = map[core.RatingKey]SeasonWait{}
	known := false
	for _, m := range auto.missing {
		e, ok := at[m.Key]
		if !ok || auto.before[m.Key] != (SeasonWait{}) {
			continue
		}
		known = true
		w := waits[m.Key].settled()
		w.Out, w.Kept = m.Out, m.Kept
		next, ok := w.Next()
		if !ok {
			continue
		}
		if next.After(now) {
			if auto.notBefore.IsZero() || next.Before(auto.notBefore) {
				auto.notBefore = next
			}
			continue
		}
		auto.before[m.Key], due[m.Key] = w, next
		auto.chosen = append(auto.chosen, e)
	}
	if !known {
		return false, ErrNotFound
	}
	if len(auto.chosen) == 0 {
		return false, nil
	}
	auto.notBefore = time.Time{}
	slices.SortStableFunc(auto.chosen, func(a, b seasonEpisode) int { return due[a.keep.TitleKey].Compare(due[b.keep.TitleKey]) })
	auto.chosen = auto.chosen[:min(len(auto.chosen), maxSeasonEpisodes)]
	return true, nil
}

// countStart counts the start for the chosen episodes.
func (s *Store) countStart(ctx context.Context, auto *automaticStart, start time.Time) error {
	for _, e := range auto.chosen {
		w := auto.before[e.keep.TitleKey]
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=?,searched_at=?,tries=?,tried_at=? WHERE keep_id=? AND title_key=?`,
			w.Searches, ms(w.Searched), w.Tries+1, ms(start), e.keep.ID, e.keep.TitleKey); err != nil {
			return err
		}
	}
	return nil
}

// takeOver takes back the try of a search in the background that a person's
// takes the place of.
func (s *Store) takeOver(ctx context.Context, season seasonKey, last seasonStarts) error {
	_, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET tries=tries-1 WHERE show_key=? AND season=? AND tries>0 AND tried_at=?`, season.show, season.season, last.started)
	return err
}

// countSQL counts an answered search, after the tries before it, if they count
// as one (SeasonWait.settled).
const countSQL = `searches=searches+1+CASE WHEN tries>=? THEN 1 ELSE 0 END,searched_at=?,tries=0,tried_at=0`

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

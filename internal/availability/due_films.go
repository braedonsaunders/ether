package availability

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// A film whose copy lies in a feed's gap (feed_gaps.go).
//
// It is searched for once its home date has passed, and what is found is stored like
// what a feed tells: the same review and the same checks decide whether it shows. A
// film without a known home date isn't searched for: nobody knows when to.
const (
	// missedFilmWindow is how long before the gap began a film can have come home. Its
	// better copies often follow days after the first.
	missedFilmWindow = 14 * 24 * time.Hour
	// missedFilmRest is how long a film isn't searched for again because of yet another
	// gap.
	missedFilmRest = 48 * time.Hour
	// missedFilmsPerDay bounds the films searched for within 24 hours. On a large library
	// 34 to 95 come home in two weeks, and most of them show without a search.
	missedFilmsPerDay = 40
	// missedFilmsHour is how many of the hour's searches may be used when a film takes
	// one. The rest is kept for an episode that is due later in the hour.
	missedFilmsHour = 15
	// missedFilmsMax bounds the films read at once, the newest first.
	missedFilmsMax = 500
)

func (s *Service) canSearchForFilms(a config.Availability) bool {
	return s.d.Search != nil && s.hasGateTable && s.hasCatalogTitles && a.Monitor && !a.DisableMovieEvidenceGate && a.ModeFor(hiddenMovies) == config.ModePlayable
}

// searchMissedFilms looks for hidden films that may lie in a feed's gap. The episodes' part
// of the round came first and counts in the same number of searches. s.dueMu is held.
func (s *Service) searchMissedFilms(ctx context.Context, input discoverySnapshot) error {
	d := &s.due
	if !s.canSearchForFilms(input.availability) {
		return nil
	}
	gap, ok, err := s.feedGap(ctx, input, core.TypeMovie)
	if err != nil || !ok {
		d.filmsMissingFrom = time.Time{}
		return err
	}
	if d.filmsMissingFrom.IsZero() {
		d.filmsMissingFrom = input.now
	}
	if input.now.Sub(d.filmsMissingFrom) < feedGapCalm || input.now.Before(d.usedUpUntil) || input.now.Before(d.pausedUntil) {
		return nil
	}
	s.noteDueDay(input.now)
	titles, err := s.missedFilms(ctx, input, gap)
	if err != nil || len(titles) == 0 {
		return err
	}
	others, err := s.searchesLeftForOthers(ctx, input)
	if err != nil || !others {
		return err
	}
	_, err = s.searchInTurn(ctx, input.now, titles, true)
	return err
}

// missedFilms are the films to search for: those that nobody has asked for yet first, and
// among them the newest.
func (s *Service) missedFilms(ctx context.Context, input discoverySnapshot, gap feedGap) ([]dueTitle, error) {
	oldest := gap.from.Add(-missedFilmWindow)
	asked, err := s.filmSearchesMade(ctx, oldest)
	if err != nil {
		return nil, err
	}
	left := missedFilmsPerDay
	for _, at := range asked {
		if input.now.Sub(at) < 24*time.Hour {
			left--
		}
	}
	if left <= 0 {
		return nil, nil
	}
	window := time.Duration(input.availability.EffectiveMovieEvidenceDays()) * 24 * time.Hour
	rows, err := s.db.QueryContext(ctx, `SELECT h.key,h.earliest_ts FROM catalog_home_release h JOIN catalog_titles t ON t.key=h.key
 WHERE h.checked=1 AND h.earliest_ts>=? AND h.earliest_ts<=? AND t.type='movie' AND t.browsable=1 AND t.adult=0 AND t.manual_type=''
 AND t.release_known=1 AND t.released_ts>? AND t.released_ts<=? AND NOT `+store.AvailabilityGateVisibleSQL("t.key")+`
 ORDER BY h.earliest_ts DESC,h.key LIMIT ?`,
		oldest.Unix(), input.now.Add(-24*time.Hour).Unix(), input.now.Add(-window).Unix(), input.now.Unix(), input.gatePolicy, missedFilmsMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type turn struct {
		title dueTitle
		again bool
	}
	var turns []turn
	for rows.Next() {
		var key core.RatingKey
		var home int64
		if err := rows.Scan(&key, &home); err != nil {
			return nil, err
		}
		last := asked[key]
		switch {
		case last.Before(time.Unix(home, 0).Add(24 * time.Hour)): // its first day is over
			turns = append(turns, turn{s.dueFilm(input, key, last), false})
		case last.Before(gap.skipped) && input.now.Sub(last) >= missedFilmRest:
			turns = append(turns, turn{s.dueFilm(input, key, last), true})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(turns, func(a, b turn) int { return cmp.Compare(store.BoolInt(a.again), store.BoolInt(b.again)) })
	titles := make([]dueTitle, min(left, len(turns)))
	for i := range titles {
		titles[i] = turns[i].title
	}
	return titles, nil
}

// filmSearchesMade is when each film was searched for since then, kept beside the
// seasons' times.
func (s *Service) filmSearchesMade(ctx context.Context, since time.Time) (map[core.RatingKey]time.Time, error) {
	out := map[core.RatingKey]time.Time{}
	if !s.hasSeasonRevealTable {
		s.revealMu.Lock()
		defer s.revealMu.Unlock()
		for key, at := range s.revealChecked {
			if key.Kind() == core.KindMovie {
				out[key] = at
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT season_key,checked_at FROM availability_season_reveal WHERE season_key>=? AND season_key<? AND checked_at>?`,
		int64(core.MovieKey(0)), int64(core.ShowKey(0)), since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var at int64
		if err := rows.Scan(&key, &at); err != nil {
			return nil, err
		}
		out[key] = time.Unix(at, 0)
	}
	return out, rows.Err()
}

func (s *Service) dueFilm(input discoverySnapshot, key core.RatingKey, asked time.Time) dueTitle {
	return dueTitle{key, false, asked, func(ctx context.Context, _ time.Time) (dueAnswer, error) {
		return s.searchDueFilm(ctx, input, key)
	}}
}

// searchDueFilm asks once for a film and stores its copies, real or not: together they
// show whether one is. The next cycle judges them as it judges what a feed tells.
func (s *Service) searchDueFilm(ctx context.Context, input discoverySnapshot, key core.RatingKey) (dueAnswer, error) {
	var none dueAnswer
	t, err := s.d.Catalog.CachedTitle(ctx, key)
	if err != nil || t == nil || t.Adult || !t.IsReleased(input.now) || !input.needsEvidence(*t) {
		return none, ctx.Err()
	}
	found, err := s.searchDue(ctx, input, core.SearchRequest{ItemKey: t.Key, Type: core.TypeMovie, ArrTitleKey: t.Key, IDs: t.IDs, Title: t.Title, OriginalTitle: t.OriginalTitle,
		EnglishTitle: t.EnglishTitle, Year: t.Year, Anime: t.IsAnime(), AlternativeTitles: t.AlternativeTitles, Released: t.Released}, *t)
	if answer := dueAnswerFor(found, err, input.now); answer.missing {
		return answer, ctx.Err()
	}
	for _, r := range found {
		r.Protocol = cmp.Or(r.Protocol, input.sources.origin(r).Protocol)
		if r.ID == "" || !input.usable(r.Protocol) || unverifiableHTTPStream(r, r.Protocol) ||
			!releasepolicy.FitsFilm(t, r) && releasepolicy.NearlyFits(t, r) == releasepolicy.NameOther {
			continue
		}
		f, ok := input.sources.of(r)
		if !ok {
			continue
		}
		if err := s.remember(ctx, f, *t, r, input.policy); err != nil {
			return none, err
		}
		s.dueCopies.Add(1)
	}
	return none, ctx.Err()
}

// searchDue sends one search for a title whose turn it is, within the day's allowance.
func (s *Service) searchDue(ctx context.Context, input discoverySnapshot, req core.SearchRequest, target core.Title) ([]core.Release, error) {
	sctx := core.WithAdmittedBackgroundSearch(s.budgetContext(core.WithUnattendedSearch(ctx), titleSearch))
	if skip := s.unselectedSources(input); len(skip) > 0 {
		sctx = core.WithIndexerSkip(sctx, skip)
	}
	sctx, op := s.startSpending(sctx, "search", "")
	sctx, cancel := context.WithTimeout(sctx, seasonRevealTimeout)
	defer cancel()
	found, err := s.d.Search(sctx, req)
	s.finishSpending(ctx, op, []spendingAnswer{{target: spendingTarget{title: target}, result: searchSpendingResult(found, err)}})
	for i := range found {
		if found[i].Info.Title == "" && found[i].Name != "" {
			found[i].Info = releaseparse.Parse(found[i].Name)
		}
	}
	return found, err
}

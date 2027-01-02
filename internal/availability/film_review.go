package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// filmReviewBatch is how many films one cycle judges at least and filmReviewFor how
	// long it goes on with more: after an update hundreds are due at once.
	// filmReviewRest is how long a film rests before it is judged again without a new copy.
	filmReviewBatch = 40
	filmReviewFor   = 20 * time.Second
	filmReviewRest  = 30 * time.Minute
	// filmReviewAsks bounds the questions of one cycle to the metadata provider.
	filmReviewAsks = 45 * time.Second
	// filmReviewLate is how many answers of one cycle can be waited for in vain. The
	// other films are then judged by what is known and asked about later.
	filmReviewLate = 2
	// filmCopiesMax bounds the saved copies read for one film, newest first.
	filmCopiesMax = 500
	// staleRefusals is how many refusals of an earlier version one cycle asks again.
	staleRefusals = 2000
	// realCopyChecks is how many copies of one title are checked in one go outside
	// the daily allowance.
	realCopyChecks = 3
)

// waitingTitleKey marks the check of a title that isn't shown before it.
type waitingTitleKey struct{}

type savedFilmCopy struct {
	id, source, generation string
	revision, firstSeen    int64
	release                core.Release
}

func (s *Service) savedFilmCopies(ctx context.Context, t *core.Title) ([]savedFilmCopy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,source_id,generation,revision,first_seen,protocol,payload FROM availability_releases
 WHERE rating_key=? ORDER BY last_seen DESC,id LIMIT ?`, int64(t.Key), filmCopiesMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []savedFilmCopy
	for rows.Next() {
		var c savedFilmCopy
		var protocol, raw string
		if err := rows.Scan(&c.id, &c.source, &c.generation, &c.revision, &c.firstSeen, &protocol, &raw); err != nil {
			return nil, err
		}
		r, err := s.decode(raw)
		if err != nil {
			continue
		}
		r.Protocol = cmp.Or(r.Protocol, protocol)
		if c.release = r; t.Key.Kind() == core.KindMovie {
			c.release = readAgain(t, r)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// readAgain reads anew what a saved copy of a film is called, for an earlier version may
// have read its name otherwise. Where today's reading says nothing, what was saved stays:
// an indexer or a plugin can have stated languages, a source or a title that the name
// doesn't have.
func readAgain(t *core.Title, r core.Release) core.Release {
	now := releaseparse.Parse(r.Name)
	if r.Name == "" || r.Info.Title == "" {
		if r.Name != "" {
			r.Info = now
		}
		return r
	}
	named := r
	named.Info = now
	ofFilm := func(r core.Release) bool {
		return releasepolicy.FitsFilm(t, r) || releasepolicy.NearlyFits(t, r) != releasepolicy.NameOther
	}
	if now.Title != "" && (ofFilm(named) || !ofFilm(r)) {
		r.Info.Title, r.Info.Year, r.Info.Edition = now.Title, now.Year, now.Edition
		r.Info.Seasons, r.Info.Episodes, r.Info.FullSeason = now.Seasons, now.Episodes, now.FullSeason
	}
	r.Info.Source, r.Info.Group = cmp.Or(now.Source, r.Info.Source), cmp.Or(now.Group, r.Info.Group)
	// An add-on's languages are stored only among those read from the name, so all that
	// were saved stay behind today's.
	saved := r.Info.Languages
	r.Info.Languages = releaseparse.MergeStatedAudio(now, r.IndexerAudioLanguages)
	for _, language := range saved {
		if !slices.ContainsFunc(r.Info.Languages, func(have string) bool { return strings.EqualFold(have, language) }) {
			r.Info.Languages = append(r.Info.Languages, language)
		}
	}
	return r
}

// FilmCopies returns the saved copies of a film or an episode, whatever was thought of them.
// Together they show whether one of them is real.
func (s *Service) FilmCopies(ctx context.Context, t *core.Title) []core.Release {
	if t == nil || t.Key.Kind() != core.KindMovie && t.Key.Kind() != core.KindEpisode {
		return nil
	}
	saved, err := s.savedFilmCopies(ctx, t)
	if err != nil {
		s.log.Debug("saved copies of a film not read", "error", err)
	}
	out := make([]core.Release, len(saved))
	for i, c := range saved {
		out[i] = c.release
	}
	return out
}

// FilmShown reports a film or an episode that is shown because a copy was found.
func (s *Service) FilmShown(ctx context.Context, key core.RatingKey) bool {
	input := s.discoverySnapshot()
	if key.Kind() == core.KindMovie && input.availability.ModeFor(hiddenMovies) == config.ModeDigital {
		marked := map[core.RatingKey]bool{}
		s.acceptObservedHomeReleases(ctx, []core.RatingKey{key}, marked)
		return marked[key]
	}
	return s.visibleGateKeys(ctx, input.gatePolicy, []core.RatingKey{key})[key]
}

// askRefusalsAgain makes refusals of an earlier version due, a part per cycle. A
// refusal given since the start is asked again a day later than any older one, so
// each is asked once.
func (s *Service) askRefusalsAgain(ctx context.Context) error {
	if s.refusalsAsked {
		return nil
	}
	if s.startedAt.IsZero() {
		s.startedAt = s.now()
	}
	// Reading and sorting them needs no writer; each part is changed by its keys.
	rows, err := s.db.QueryContext(ctx, `SELECT id,rating_key,source_id FROM availability_releases WHERE state='policy' AND reason IN (?,?,?,?) AND next_check>0 AND next_check<?
 ORDER BY priority DESC,rating_key,id LIMIT ?`,
		releasepolicy.PostedBeforeHomeRelease, releasepolicy.PostedBeforeScreening, releasepolicy.PostedBeforeBroadcast, releasepolicy.PackWithoutList, s.startedAt.Add(24*time.Hour).Unix(), staleRefusals)
	if err != nil {
		return err
	}
	defer rows.Close()
	type refusal struct {
		id, source string
		key        int64
	}
	var refusals []refusal
	for rows.Next() {
		var r refusal
		if err := rows.Scan(&r.id, &r.key, &r.source); err != nil {
			return err
		}
		refusals = append(refusals, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for part := range slices.Chunk(refusals, 250) {
		if err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
			for _, r := range part {
				if _, err := tx.ExecContext(ctx, `UPDATE availability_releases SET next_check=0 WHERE id=? AND rating_key=? AND source_id=? AND state='policy'`, r.id, r.key, r.source); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	s.refusalsAsked = len(refusals) < staleRefusals
	return nil
}

// reviewFilms judges the due copies of films that aren't shown yet, each film from
// all its saved copies at once and without asking anybody. What it accepts is left
// to the checks.
func (s *Service) reviewFilms(ctx context.Context) error {
	s.filmsInReview = false
	source, ok := s.d.Validator.(feedEvaluator)
	if !ok {
		return nil
	}
	if err := s.askRefusalsAgain(ctx); err != nil {
		return err
	}
	input, ok, err := s.checkInput(ctx)
	if err != nil || !ok {
		return err
	}
	mode := input.availability.ModeFor(hiddenMovies)
	if mode != config.ModePlayable && mode != config.ModeDigital {
		return nil
	}
	now := input.now
	// A change of the owner's settings judges also what isn't due, as the checks do.
	query, args := `SELECT rating_key FROM availability_releases AS release WHERE next_check<=?`, []any{now.Unix()}
	if s.reviewPolicy != input.policy {
		s.reviewPolicy, s.filmsReviewed = input.policy, nil // judged by other settings
	}
	if s.lastReviewPolicy != input.policy {
		query, args = `SELECT rating_key FROM availability_releases AS release WHERE (next_check<=? OR policy<>?)`, append(args, input.policy)
	}
	query += ` AND rating_key>=? AND rating_key<?`
	args = append(args, int64(core.MovieKey(0)), int64(core.ShowKey(0)))
	if mode == config.ModePlayable && s.hasGateTable && input.gatePolicy != "" {
		query += ` AND NOT ` + store.AvailabilityGateVisibleSQL("release.rating_key")
		args = append(args, input.gatePolicy)
	}
	rows, err := s.db.QueryContext(ctx, query+` GROUP BY rating_key ORDER BY MAX(priority) DESC,rating_key`, args...)
	if err != nil {
		return err
	}
	for key, until := range s.filmsReviewed {
		if !now.Before(until) {
			delete(s.filmsReviewed, key)
		}
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		if _, rests := s.filmsReviewed[key]; !rests {
			keys = append(keys, key)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		s.lastReviewPolicy = input.policy
		return nil
	}
	parent := ctx
	s.filmsInReview = true
	ctx = offRequest(core.WithLocalResponse(ctx))
	ev, err := source.FeedEvaluation(ctx)
	if err != nil {
		return err
	}
	defer ev.Close()
	// A metadata provider that hangs doesn't hold up what needs no answer from it.
	online, stop := context.WithTimeout(parent, filmReviewAsks)
	defer stop()
	s.datesLate = 0
	started := time.Now()
	for i, key := range keys {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if i >= filmReviewBatch && (time.Since(started) >= s.filmReviewFor || s.datesLate >= filmReviewLate) {
			break // the next cycle goes on, and asks again if the provider hangs
		}
		if s.filmsReviewed == nil {
			s.filmsReviewed = map[core.RatingKey]time.Time{}
		}
		judged, err := s.reviewFilm(ctx, online, input, ev, key, mode == config.ModeDigital)
		if err != nil {
			s.filmsReviewed[key] = now.Add(filmReviewRest) // it doesn't hold up the others
			return err
		}
		if judged {
			s.filmsReviewed[key] = now.Add(filmReviewRest)
		}
	}
	return nil
}

// reviewFilm reports whether it judged the film. One whose dates there was no time to
// ask for isn't judged and stays due.
func (s *Service) reviewFilm(ctx, online context.Context, input discoverySnapshot, ev core.FeedEvaluation, key core.RatingKey, digital bool) (bool, error) {
	t, err := s.verifyTitle(ctx, key, input.now)
	if err != nil || t == nil || t.Adult || !t.IsReleased(input.now) {
		return true, nil // the checks set these aside
	}
	next := input.now.Add(24 * time.Hour).Unix()
	answered := true
	ask := func() (bool, error) {
		if s.datesLate >= filmReviewLate {
			answered = false
			next = input.now.Add(catalog.ReleaseDatesRetry).Unix()
			return true, nil
		}
		if online.Err() != nil {
			return false, ctx.Err()
		}
		dated, err := s.readReleaseDates(online, t)
		if err != nil {
			if online.Err() != nil {
				return false, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				s.datesLate++
			}
			answered = false
			next = input.now.Add(catalog.ReleaseDatesRetry).Unix()
		}
		t = dated
		return true, nil
	}
	if dates := releasepolicy.MoviePublicationFor(t, input.now); dates.AskFirst() {
		if asked, err := ask(); !asked {
			return false, err
		}
		if dates.DatesIncomplete && !answered {
			// Judged by its home dates alone a film in cinemas could show, or its real
			// copies be refused for a day. Its copies are due again after a while.
			_, err := s.db.ExecContext(ctx, `UPDATE availability_releases SET next_check=? WHERE rating_key=? AND next_check<=?`, next, int64(key), input.now.Unix())
			return true, err
		}
	}
	saved, err := s.savedFilmCopies(ctx, t)
	if err != nil || len(saved) == 0 {
		return true, err
	}
	releases := make([]core.Release, len(saved))
	for i, c := range saved {
		releases[i] = c.release
	}
	verdicts, err := ev.Evaluate(ctx, t, releases)
	if err != nil || len(verdicts) != len(saved) {
		return true, err
	}
	if allDoubted(verdicts) {
		// A home date or a watch provider may have come in since.
		before := releasepolicy.MoviePublicationFor(t, input.now)
		if asked, err := ask(); !asked {
			return false, err
		}
		if releasepolicy.MoviePublicationFor(t, input.now) != before {
			if verdicts, err = ev.Evaluate(ctx, t, releases); err != nil || len(verdicts) != len(saved) {
				return true, err
			}
		}
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.policy)
	if err != nil {
		return true, err
	}
	defer finish()
	real := false
	for i, v := range verdicts {
		c := saved[i]
		if v.Reason == "" {
			real = real || releasepolicy.NamesHomeSource(c.release)
			if !digital {
				// A copy that was refused before goes to the checks now.
				if _, err := tx.ExecContext(ctx, `UPDATE availability_releases SET state='observed',reason='',next_check=0
 WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=? AND state='policy' AND next_check>?`,
					c.id, int64(key), c.source, c.generation, c.revision, input.now.Unix()); err != nil {
					return true, err
				}
				continue
			}
		}
		state := "policy"
		if v.Reason == "" {
			state = "observed"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE availability_releases SET state=?,reason=?,verified_at=0,policy=?,next_check=?
 WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=? AND (next_check<=? OR policy<>?)`,
			state, v.Reason, input.policy, next, c.id, int64(key), c.source, c.generation, c.revision, input.now.Unix(), input.policy); err != nil {
			return true, err
		}
	}
	changed := false
	if real && !releasepolicy.MoviePublicationFor(t, input.now).DatesUnknown {
		added, err := insertHomeReleaseSources(ctx, tx, []core.RatingKey{key})
		if err != nil {
			return true, err
		}
		changed = added > 0
	}
	if err := tx.Commit(); err != nil {
		return true, err
	}
	if changed {
		s.gateChanged()
	}
	return true, nil
}

// hideUnavailable takes a title away that was shown before a check, when every
// real copy has turned out to be missing. Anything that can't be told leaves it.
func (s *Service) hideUnavailable(ctx context.Context, policy string, t *core.Title) error {
	if !s.hasGateTable || policy == "" || !copiesDecide(t, s.now()) {
		return nil
	}
	if p := releasepolicy.MoviePublicationFor(t, s.now()); p.DoubtOver || p.LateSettled {
		return nil // it is out by now, whatever is saved
	}
	hidden, err := s.closeUnavailable(ctx, policy, t.Key)
	if err != nil || !hidden {
		return err
	}
	s.gateChanged()
	return s.forgetPlayableEpisode(ctx, t.Key)
}

func (s *Service) closeUnavailable(ctx context.Context, policy string, key core.RatingKey) (bool, error) {
	tx, finish, err := s.beginPolicyWrite(ctx, policy)
	if err != nil {
		return false, err
	}
	defer finish()
	res, err := tx.ExecContext(ctx, `UPDATE availability_gate SET closed=1,updated_at=? WHERE policy=? AND rating_key=? AND closed=0 AND source_id=?
 AND EXISTS (SELECT 1 FROM availability_releases WHERE rating_key=? AND state='unavailable')
 AND NOT EXISTS (SELECT 1 FROM availability_releases WHERE rating_key=? AND state NOT IN ('unavailable','policy'))`,
		s.now().Unix(), policy, int64(key), searchEvidenceSource, int64(key), int64(key))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, tx.Commit()
}

// allDoubted reports that no copy is accepted, and one of them only because nothing
// shows yet that it is real.
func allDoubted(verdicts []core.FeedVerdict) bool {
	doubted := false
	for _, v := range verdicts {
		if v.Reason == "" {
			return false
		}
		doubted = doubted || releasepolicy.DoubtedReason(v.Reason)
	}
	return doubted
}

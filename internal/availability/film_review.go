package availability

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	// filmReviewBatch is how many films one cycle judges, filmReviewRest how long
	// a film rests before it is judged again without a new copy.
	filmReviewBatch = 40
	filmReviewRest  = 30 * time.Minute
	// filmReviewAsks bounds the questions of one cycle to the metadata provider.
	filmReviewAsks = 45 * time.Second
	// filmCopiesMax bounds the saved copies read for one film, newest first.
	filmCopiesMax = 500
	// staleRefusals is how many refusals of an earlier version one cycle asks again.
	staleRefusals = 2000
	// realFilmChecks is how many copies of one film are checked in one go outside
	// the daily allowance.
	realFilmChecks = 3
)

// waitingTitleKey marks the check of a title that isn't shown before it.
type waitingTitleKey struct{}

type savedFilmCopy struct {
	id, source, generation string
	revision               int64
	release                core.Release
}

func (s *Service) savedFilmCopies(ctx context.Context, key core.RatingKey) ([]savedFilmCopy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,source_id,generation,revision,protocol,payload FROM availability_releases
 WHERE rating_key=? ORDER BY last_seen DESC,id LIMIT ?`, int64(key), filmCopiesMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []savedFilmCopy
	for rows.Next() {
		var c savedFilmCopy
		var protocol, raw string
		if err := rows.Scan(&c.id, &c.source, &c.generation, &c.revision, &protocol, &raw); err != nil {
			return nil, err
		}
		r, err := s.decode(raw)
		if err != nil {
			continue
		}
		r.Protocol = cmp.Or(r.Protocol, protocol)
		c.release = r
		out = append(out, c)
	}
	return out, rows.Err()
}

// FilmCopies returns the saved copies of a film, whatever was thought of them.
// Together they show whether one of them is real.
func (s *Service) FilmCopies(ctx context.Context, t *core.Title) []core.Release {
	if t == nil || t.Key.Kind() != core.KindMovie {
		return nil
	}
	saved, err := s.savedFilmCopies(ctx, t.Key)
	if err != nil {
		s.log.Debug("saved copies of a film not read", "error", err)
	}
	out := make([]core.Release, len(saved))
	for i, c := range saved {
		out[i] = c.release
	}
	return out
}

// FilmShown reports a film that is shown because a copy was found.
func (s *Service) FilmShown(ctx context.Context, key core.RatingKey) bool {
	input := s.discoverySnapshot()
	if input.availability.ModeFor(hiddenMovies) == config.ModeDigital {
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
	res, err := s.db.ExecContext(ctx, `UPDATE availability_releases SET next_check=0 WHERE (id,rating_key,source_id) IN (
 SELECT id,rating_key,source_id FROM availability_releases WHERE state='policy' AND reason IN (?,?) AND next_check>0 AND next_check<?
 ORDER BY priority DESC,rating_key,id LIMIT ?)`,
		releasepolicy.PostedBeforeHomeRelease, releasepolicy.PostedBeforeScreening, s.startedAt.Add(24*time.Hour).Unix(), staleRefusals)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	s.refusalsAsked = err == nil && n < staleRefusals
	return err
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
	input := s.discoverySnapshot()
	mode := input.availability.ModeFor(hiddenMovies)
	if mode != config.ModePlayable && mode != config.ModeDigital {
		return nil
	}
	now := input.now
	query := `SELECT rating_key FROM availability_releases AS release WHERE next_check<=? AND rating_key>=? AND rating_key<?`
	args := []any{now.Unix(), int64(core.MovieKey(0)), int64(core.ShowKey(0))}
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
	for len(keys) < filmReviewBatch && rows.Next() {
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
	if err != nil || len(keys) == 0 {
		return err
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
	for _, key := range keys {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.filmsReviewed == nil {
			s.filmsReviewed = map[core.RatingKey]time.Time{}
		}
		s.filmsReviewed[key] = now.Add(filmReviewRest)
		if err := s.reviewFilm(ctx, online, input, ev, key, mode == config.ModeDigital); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) reviewFilm(ctx, online context.Context, input discoverySnapshot, ev core.FeedEvaluation, key core.RatingKey, digital bool) error {
	t, err := s.verifyTitle(ctx, key, input.now)
	if err != nil || t == nil || t.Adult || !t.IsReleased(input.now) {
		return nil // the checks set these aside
	}
	t = s.withReleaseDates(online, t, input.now)
	saved, err := s.savedFilmCopies(ctx, key)
	if err != nil || len(saved) == 0 {
		return err
	}
	releases := make([]core.Release, len(saved))
	for i, c := range saved {
		releases[i] = c.release
	}
	verdicts, err := ev.Evaluate(ctx, t, releases)
	if err != nil || len(verdicts) != len(saved) {
		return err
	}
	if allDoubted(verdicts) && online.Err() == nil {
		// A home date or a watch provider may have come in since. The catalogue asks
		// once a day.
		dated := s.readReleaseDates(online, t)
		if releasepolicy.MoviePublicationFor(dated, input.now) != releasepolicy.MoviePublicationFor(t, input.now) {
			t = dated
			if verdicts, err = ev.Evaluate(ctx, t, releases); err != nil || len(verdicts) != len(saved) {
				return err
			}
		}
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.policy)
	if err != nil {
		return err
	}
	defer finish()
	next := input.now.Add(24 * time.Hour).Unix()
	real := false
	for i, v := range verdicts {
		c := saved[i]
		if v.Reason == "" {
			real = real || releasepolicy.NamesHomeSource(c.release)
			if !digital {
				continue
			}
		}
		state := "policy"
		if v.Reason == "" {
			state = "observed"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE availability_releases SET state=?,reason=?,verified_at=0,policy=?,next_check=?
 WHERE id=? AND rating_key=? AND source_id=? AND generation=? AND revision=? AND next_check<=?`,
			state, v.Reason, input.policy, next, c.id, int64(key), c.source, c.generation, c.revision, input.now.Unix()); err != nil {
			return err
		}
	}
	changed := false
	if real && !releasepolicy.MoviePublicationFor(t, input.now).DatesUnknown {
		added, err := insertHomeReleaseSources(ctx, tx, []core.RatingKey{key})
		if err != nil {
			return err
		}
		changed = added > 0
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed {
		s.gateChanged()
	}
	return nil
}

// hideUnavailableFilm takes a film away that was shown before a check, when every
// real copy has turned out to be missing. Anything that can't be told leaves it.
func (s *Service) hideUnavailableFilm(ctx context.Context, policy string, key core.RatingKey) error {
	if !s.hasGateTable || policy == "" || key.Kind() != core.KindMovie {
		return nil
	}
	t, err := s.verifyTitle(ctx, key, s.now())
	if err != nil || t == nil {
		return err
	}
	if p := releasepolicy.MoviePublicationFor(t, s.now()); p.DoubtOver || p.LateSettled {
		return nil // it is out by now, whatever is saved
	}
	tx, finish, err := s.beginPolicyWrite(ctx, policy)
	if err != nil {
		return err
	}
	defer finish()
	res, err := tx.ExecContext(ctx, `UPDATE availability_gate SET closed=1,updated_at=? WHERE policy=? AND rating_key=? AND closed=0 AND source_id=?
 AND EXISTS (SELECT 1 FROM availability_releases WHERE rating_key=? AND state='unavailable')
 AND NOT EXISTS (SELECT 1 FROM availability_releases WHERE rating_key=? AND state NOT IN ('unavailable','policy'))`,
		s.now().Unix(), policy, int64(key), searchEvidenceSource, int64(key), int64(key))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return err
	}
	if n > 0 {
		s.gateChanged()
	}
	return nil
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

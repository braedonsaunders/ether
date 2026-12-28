package availability

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

type gateCarryReview struct {
	policy string
	cursor core.RatingKey
	next   time.Time
	silent bool // the metadata provider hangs: no more questions in this round
	rounds int  // with a film that got no answer
}

// carryAskRounds is how often films without an answer are asked about after a start, an
// hour apart. They stay visible after it, too.
const carryAskRounds = 24

// discoveryGateKeys trusts current-policy openings and checks carried ones
// against local evidence before using them for the requested titles.
func (s *Service) discoveryGateKeys(ctx context.Context, input discoverySnapshot, keys []core.RatingKey, titles map[core.RatingKey]*core.Title) (map[core.RatingKey]bool, map[core.RatingKey]bool) {
	open := s.visibleGateKeys(ctx, input.gatePolicy, keys)
	current := s.gateKeys(ctx, "g.policy=? AND g.closed=0 AND ", []any{input.gatePolicy}, keys)
	var carried []core.RatingKey
	for key := range open {
		if !current[key] {
			carried = append(carried, key)
		}
	}
	rejected := map[core.RatingKey]bool{}
	if len(carried) > 0 {
		if _, closed, err := s.evaluateCarriedGates(ctx, input, carried, titles); err == nil {
			for _, key := range closed {
				delete(open, key)
				rejected[key] = true
			}
		}
	}
	return open, rejected
}

// reviewCarriedGates walks a small indexed batch per monitor cycle. Existing
// admissions stay visible until current local evidence establishes that none
// of a title's retained candidates qualify. Missing evidence, temporary
// failures, and accepted but unverified candidates leave the admission carried.
func (s *Service) reviewCarriedGates(ctx context.Context) (bool, error) {
	input := s.discoverySnapshot()
	policy := input.gatePolicy
	if s.carryReview.policy != policy {
		// What the settings before have decided is no longer to be judged again.
		if before := s.carryReview.policy; before != "" {
			if err := s.settleDecidedMarks(ctx, before); err != nil {
				return false, err
			}
		}
		s.carryReview = gateCarryReview{policy: policy}
	}
	if input.now.Before(s.carryReview.next) {
		return false, nil
	}

	const batchSize = 16
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT g.rating_key FROM availability_gate g
 WHERE g.closed=0 AND g.rating_key>? AND NOT EXISTS (
 SELECT 1 FROM availability_gate current_gate WHERE current_gate.policy=? AND current_gate.rating_key=g.rating_key)
 ORDER BY g.rating_key LIMIT ?`, int64(s.carryReview.cursor), policy, batchSize)
	if err != nil {
		return false, err
	}
	var keys []core.RatingKey
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return false, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	if len(keys) == 0 {
		if err := s.settleDecidedMarks(ctx, policy); err != nil {
			return false, err
		}
		rounds := s.carryReview.rounds + 1
		s.carryReview = gateCarryReview{policy: policy, next: input.now.Add(time.Hour), rounds: rounds, silent: rounds >= carryAskRounds}
		return false, nil
	}

	parent := ctx
	ctx = offRequest(core.WithLocalResponse(ctx))
	titles, err := s.gateSeedTitles(ctx, keys, input.now)
	if err != nil {
		return false, err
	}
	again, err := s.judgedAgain(ctx, keys)
	if err != nil {
		return false, err
	}
	if err := s.completeDates(parent, input.now, titles, again); err != nil {
		return false, err
	}
	openings, rejected, err := s.evaluateCarriedGates(ctx, input, keys, titles)
	if err != nil || s.currentGatePolicy() != policy {
		return false, err
	}
	var closed bool
	if len(openings) != 0 || len(rejected) != 0 || len(again) != 0 {
		closed, err = s.publishCarryReview(ctx, input, openings, rejected, again)
		if err != nil {
			return false, err
		}
		for _, key := range rejected {
			if err := s.forgetPlayableEpisode(ctx, key); err != nil {
				return false, err
			}
		}
	}
	s.carryReview.cursor = keys[len(keys)-1]
	return closed, nil
}

// completeDates asks for the cinema dates of films that are to be judged again and that
// an older version stored without them. Without an answer such a film stays marked and
// visible, and its turn comes again in an hour.
func (s *Service) completeDates(ctx context.Context, now time.Time, titles map[core.RatingKey]*core.Title, again map[core.RatingKey]bool) error {
	for key := range again {
		t := titles[key]
		if t == nil || !releasepolicy.MoviePublicationFor(t, now).DatesIncomplete {
			continue
		}
		err := catalog.ErrReleaseDatesUnanswered
		if !s.carryReview.silent {
			titles[key], err = s.readReleaseDates(ctx, t)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.carryReview.silent = errors.Is(err, context.DeadlineExceeded)
		}
		// Without a key nobody was asked, and there is no error.
		if err != nil || releasepolicy.MoviePublicationFor(titles[key], now).DatesIncomplete {
			delete(again, key)
		}
	}
	return nil
}

func (s *Service) publishCarryReview(ctx context.Context, input discoverySnapshot, openings []gateOpening, rejected []core.RatingKey, again map[core.RatingKey]bool) (bool, error) {
	keys := make([]core.RatingKey, 0, len(openings))
	for _, opening := range openings {
		keys = append(keys, opening.key)
	}
	if err := s.recordPlayableEpisodes(ctx, keys, input.now); err != nil {
		return false, err
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.gatePolicy)
	if err != nil {
		return false, err
	}
	defer finish()
	added, err := insertGateBatch(ctx, tx, input.gatePolicy, openings, input.now.Unix())
	if err != nil {
		return false, err
	}
	closed := false
	for _, key := range rejected {
		res, err := tx.ExecContext(ctx, `INSERT INTO availability_gate(policy,rating_key,first_playable_at,updated_at,closed)
 VALUES(?,?,0,?,1) ON CONFLICT(policy,rating_key) DO NOTHING`, input.gatePolicy, int64(key), input.now.Unix())
		if err != nil {
			return false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			closed = true
		}
	}
	for key := range again {
		if err := settleJudgedAgain(ctx, tx, key, slices.Contains(rejected, key)); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if closed || added > 0 {
		s.gateChanged()
	}
	return closed, nil
}

func (s *Service) evaluateCarriedGates(ctx context.Context, input discoverySnapshot, keys []core.RatingKey, titles map[core.RatingKey]*core.Title) ([]gateOpening, []core.RatingKey, error) {
	again, err := s.judgedAgain(ctx, keys)
	if err != nil {
		return nil, nil, err
	}
	feeds := input.sources.byID
	source, encoded := s.discoveryKeys(keys)
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,source_id,generation,payload,state,reason,first_seen,
 COALESCE((SELECT MIN(first_playable_at) FROM availability_gate g WHERE g.rating_key=availability_releases.rating_key AND g.closed=0),0) FROM availability_releases
 WHERE last_seen>=? AND rating_key IN (`+source+`)`, input.retentionCutoff().Unix(), encoded)
	if err != nil {
		return nil, nil, err
	}
	var pairs []feedPair
	var verifiedSources []string
	var firstSeen, opened []int64
	seen := make(map[core.RatingKey]bool)
	keep := make(map[core.RatingKey]bool)
	// settings marks titles with a copy that only the owner's settings refuse.
	settings := make(map[core.RatingKey]bool)
	for rows.Next() {
		var key core.RatingKey
		var source, generation, payload, state, reason string
		var seenAt, openedAt int64
		if err := rows.Scan(&key, &source, &generation, &payload, &state, &reason, &seenAt, &openedAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		t := titles[key]
		if t == nil || t.Adult || !again[key] && !input.needsEvidence(*t) {
			continue
		}
		f := feeds[source]
		if source != "probe" && (f.ID == "" || !selected(input.availability.IndexerIDs, source)) {
			// A removed, disabled or unselected source says nothing about
			// the title: its evidence is missing, so the admission stays carried.
			continue
		}
		seen[key] = true
		// Copies can't speak against a film whose cinema dates aren't stored.
		keep[key] = keep[key] || again[key] && releasepolicy.MoviePublicationFor(t, input.now).DatesIncomplete
		if source != "probe" && f.Generation != generation {
			settings[key] = settings[key] || !again[key]
			continue
		}
		r, err := s.decode(payload)
		if err != nil {
			keep[key] = true
			continue
		}
		if t.Type == core.TypeMovie {
			r = readAgain(t, r)
		}
		r.Protocol = cmp.Or(r.Protocol, f.Protocol)
		if !input.usable(r.Protocol) {
			settings[key] = settings[key] || !again[key]
			continue
		}
		// A successful user-initiated playback is still evidence for
		// an on-demand stream. The direct-link rule applies to speculative
		// admissions and should not undo real playback.
		if unverifiableHTTPStream(r, r.Protocol) && (state != "verified" || reason != playbackEvidenceReason) {
			continue
		}
		pairs = append(pairs, feedPair{t: t, r: r})
		firstSeen, opened = append(firstSeen, seenAt), append(opened, openedAt)
		verifiedSource := ""
		if state == "verified" {
			verifiedSource = source
		}
		verifiedSources = append(verifiedSources, verifiedSource)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	rejected := make([]string, len(pairs))
	accepted := s.judgeWithRejections(ctx, pairs, false, rejected)
	posted := postedByNow(pairs, firstSeen)
	// why holds the films with a copy that was there when they were opened.
	why := map[core.RatingKey]bool{}
	for i, pair := range pairs {
		why[pair.t.Key] = why[pair.t.Key] || firstSeen[i] <= opened[i]
	}
	var openings []gateOpening
	for i, pair := range pairs {
		if accepted[i] && verifiedSources[i] != "" {
			openings = append(openings, gateOpening{key: pair.t.Key, source: verifiedSources[i]})
		}
		// Viewers see this film. Only what can't be its home release speaks against it,
		// and what the owner has set, unless an update has it judged again.
		reason := rejected[i]
		film := pair.t.Type == core.TypeMovie
		byRule := film && (again[pair.t.Key] || releasepolicy.DoubtedReason(reason) || strings.Contains(reason, "mismatch"))
		// A copy found after the film was opened isn't why it is seen: a search brings
		// fakes and other films. Only a real one holds it. Where no copy from before is
		// left, nobody knows any more why it was opened. A copy from a service may also
		// have been found after it, by the version before the update: no fake is known
		// that was.
		found := film && opened[i] > 0 && firstSeen[i] > opened[i] && why[pair.t.Key]
		if found && releasepolicy.FromAService(pair.t, posted[i], input.now) {
			found = s.began > 0 && firstSeen[i] >= s.began
		}
		if reason == "" || byRule && !found && !releasepolicy.DefaultFilmRule.SpeaksAgainstShown(pair.t, posted[i], input.now) {
			keep[pair.t.Key] = true
		}
		if pair.t.Type == core.TypeEpisode {
			byRule = again[pair.t.Key]
			if keepsEpisodeShown(reason, byRule) || byRule && !surelyWithoutCopy(pair.t, pair.r) {
				keep[pair.t.Key] = true
			}
		}
		if !byRule && !(film && releasepolicy.RecordedInCinema(pair.r)) {
			settings[pair.t.Key] = true
		}
	}
	var closed []core.RatingKey
	for _, key := range keys {
		if seen[key] && !keep[key] {
			closed = append(closed, key)
		}
	}
	if len(closed) > 0 {
		// A film that somebody has played, that is out at home or whose cinema dates
		// aren't stored goes for the owner's settings alone.
		played, err := s.playedFilms(ctx, closed)
		if err != nil {
			return nil, nil, err
		}
		closed = slices.DeleteFunc(closed, func(key core.RatingKey) bool {
			dates := releasepolicy.MoviePublicationFor(titles[key], input.now)
			return !settings[key] && (played[key] || dates.OutAtHome || dates.DatesIncomplete)
		})
	}
	return openings, closed, ctx.Err()
}

// postedByNow gives the copies of films the earliest posting time that is known for a
// copy of their name. None was posted after the day on which Ether first saw it.
func postedByNow(pairs []feedPair, firstSeen []int64) []core.Release {
	type named struct {
		key  core.RatingKey
		name string
	}
	of := func(p feedPair) named { return named{p.t.Key, strings.Join(releaseparse.Tokens(p.r.Name), " ")} }
	earliest := map[named]time.Time{}
	for i, p := range pairs {
		at, seen := releasepolicy.PostedAt(p.r), time.Unix(firstSeen[i], 0)
		if firstSeen[i] > 0 && (at.IsZero() || at.After(seen)) {
			at = seen
		}
		if known, ok := earliest[of(p)]; !at.IsZero() && (!ok || at.Before(known)) {
			earliest[of(p)] = at
		}
	}
	out := make([]core.Release, len(pairs))
	for i, p := range pairs {
		out[i] = p.r
		if p.t.Type == core.TypeMovie {
			out[i].PubDate, out[i].UsenetDate = earliest[of(p)], time.Time{}
		}
	}
	return out
}

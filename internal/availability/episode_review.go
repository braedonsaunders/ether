package availability

import (
	"cmp"
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	// feedAgainPage releases are read again at once, feedAgainPages times a cycle.
	feedAgainPage  = 100
	feedAgainPages = 20
	feedAgainTime  = 15 * time.Second
	// feedAgainFirst is how far back the first reading after a start goes: what an
	// earlier version dropped because the episode's listed day was still to come.
	feedAgainFirst = 40 * 24 * time.Hour
	// Later readings find what came before its episode was in the catalogue.
	feedAgainRest = 6 * time.Hour
	feedAgainLast = 3 * 24 * time.Hour
	// seasonPartsTime bounds the questions about the parts of a season.
	seasonPartsTime = 30 * time.Second
)

// feedRereading is how far the stored releases have been read again, newest first.
type feedRereading struct {
	seen       int64 // of the last release read; zero begins anew
	id, source string
	until      int64
	due        time.Time
	first      time.Time // when the first reading after the start was done
	again      bool      // begin anew: more copies can be tied now
}

// readFeedAgain ties stored releases to waiting episodes that weren't known, or
// weren't let through, when the releases came. It asks nobody.
func (s *Service) readFeedAgain(ctx context.Context) error {
	input := s.discoverySnapshot()
	w := &s.feedAgain
	if w.again && w.seen == 0 {
		w.again, w.due = false, w.first
	}
	if input.now.Before(w.due) || input.availability.ModeFor(hiddenShows) != config.ModePlayable {
		return nil
	}
	if w.due.IsZero() && !s.episodesRejudged && s.hasCatalogTitles {
		pass, err := readRulePass(ctx, s.db, episodeRulePass, episodeRule)
		if err != nil {
			return err
		}
		s.episodesRejudged = pass.Done
	}
	if w.seen == 0 {
		back := feedAgainLast
		if w.due.IsZero() || input.now.Sub(w.first) < feedAgainRest {
			// Also when the first reading has shown what it didn't know.
			back = feedAgainFirst
		}
		w.seen, w.until = input.now.Unix()+1, input.now.Add(-back).Unix()
	}
	if c, ok := s.d.Catalog.(interface {
		WithReleaseNames(context.Context) context.Context
	}); ok {
		ctx = c.WithReleaseNames(ctx)
	}
	started := time.Now()
	first := w.due.IsZero()
	for range feedAgainPages {
		if time.Since(started) > feedAgainTime {
			return nil // the next cycle goes on
		}
		n, err := s.readFeedPageAgain(ctx, input, w)
		if err != nil {
			return err
		}
		if n < feedAgainPage {
			*w = feedRereading{due: input.now.Add(feedAgainRest), first: w.first, again: w.again}
			if first {
				w.first = input.now
			}
			return nil
		}
	}
	return nil
}

// withNumbersReadAgain reads anew which episode of what a saved copy says it is, for an
// earlier version may have read it otherwise. The rest stays as it was saved: an indexer
// or a plugin can have stated languages, a source or a height that the name doesn't have.
func withNumbersReadAgain(r core.Release) core.ReleaseInfo {
	now, info := releaseparse.Parse(r.Name), r.Info
	if info.Title == "" {
		return now
	}
	if now.Title != "" && (len(now.Episodes) > 0 || len(now.AbsoluteEpisodes) > 0 || now.AirDate != "" || now.FullSeason) {
		info.Title, info.Year, info.AirDate = now.Title, now.Year, now.AirDate
		info.Seasons, info.Episodes, info.AbsoluteEpisodes, info.FullSeason = now.Seasons, now.Episodes, now.AbsoluteEpisodes, now.FullSeason
		info.Cour, info.CourRelative = now.Cour, now.CourRelative
	}
	info.Group = cmp.Or(now.Group, info.Group)
	return info
}

// readSeasonParts asks how copies divide the only season of a series, where some came
// that count so, and has the stored feed read again when that is known now.
func (s *Service) readSeasonParts(ctx context.Context) error {
	c, ok := s.d.Catalog.(interface {
		ReadSeasonParts(context.Context) (int, error)
	})
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, seasonPartsTime)
	defer cancel()
	found, err := c.ReadSeasonParts(ctx)
	s.feedAgain.again = s.feedAgain.again || found > 0
	return err
}

func (s *Service) readFeedPageAgain(ctx context.Context, input discoverySnapshot, w *feedRereading) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,source_id,generation,seen_at,payload FROM availability_feed_items
 WHERE seen_at>=? AND seen_at<=? AND (seen_at<? OR id>? OR id=? AND source_id>?) ORDER BY seen_at DESC,id,source_id LIMIT ?`,
		w.until, w.seen, w.seen, w.id, w.id, w.source, feedAgainPage)
	if err != nil {
		return 0, err
	}
	var releases []core.Release
	var feeds []core.ReleaseFeed
	n := 0
	for rows.Next() {
		var generation, raw string
		if err := rows.Scan(&w.id, &w.source, &generation, &w.seen, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		n++
		feed := input.sources.byID[w.source]
		if feed.ID == "" || feed.Generation != generation || !selected(input.availability.IndexerIDs, feed.ID) {
			continue
		}
		r, err := s.decode(raw)
		if err != nil {
			continue
		}
		if r.Info = withNumbersReadAgain(r); len(r.Info.Episodes) == 0 && len(r.Info.AbsoluteEpisodes) == 0 && r.Info.AirDate == "" && !r.Info.FullSeason {
			continue
		}
		releases, feeds = append(releases, r), append(feeds, feed)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(releases) == 0 {
		return n, err
	}
	matches, err := s.d.Catalog.ReleaseMatches(ctx, releases)
	if err != nil {
		return 0, err
	}
	waiting := map[core.RatingKey]*core.Title{}
	var keys []core.RatingKey
	for _, titles := range matches {
		for i, t := range titles {
			if t.Type == core.TypeEpisode && !t.Adult && input.awaitsCopy(t) && waiting[t.Key] == nil {
				waiting[t.Key], keys = &titles[i], append(keys, t.Key)
			}
		}
	}
	for key := range s.visibleGateKeys(ctx, input.gatePolicy, keys) {
		// A new episode that an earlier version opened is judged by all its copies, so
		// the ones that version tied to nothing have to be with them.
		if s.episodesRejudged || !copiesDecide(waiting[key], input.now) {
			delete(waiting, key)
		}
	}
	if len(waiting) == 0 {
		return n, nil
	}
	stored := s.storedObservationStates(ctx, waiting)
	for i, titles := range matches {
		for _, t := range titles {
			if waiting[t.Key] == nil {
				continue
			}
			if _, known := stored[observationKey(releases[i].ID, t.Key, feeds[i].ID)]; known {
				continue
			}
			releases[i].Protocol = cmp.Or(releases[i].Protocol, feeds[i].Protocol)
			if err := s.remember(ctx, feeds[i], t, releases[i], input.policy); err != nil {
				return 0, err
			}
		}
	}
	return n, nil
}

// askAgainAt is when a refused copy is judged again. A copy of an episode that is
// only too early counts as soon as the episode's day is over.
func (s *Service) askAgainAt(ctx context.Context, t *core.Title, r core.Release, reason string, now time.Time) time.Time {
	if v, ok := s.d.Validator.(interface {
		EpisodeCopyDue(context.Context, *core.Title, core.Release) time.Time
	}); ok && reason == releasepolicy.PostedBeforeBroadcast {
		return v.EpisodeCopyDue(ctx, t, r)
	}
	return now.Add(24 * time.Hour)
}

// openUnchecked shows a title for a real copy that nobody could check. An episode
// that is listed for a later day is out from now on.
func (s *Service) openUnchecked(ctx context.Context, policy string, t *core.Title, now time.Time) error {
	if t.Type == core.TypeEpisode && !t.IsReleased(now) {
		if err := s.recordPlayableEpisode(ctx, t.Key, now); err != nil {
			return err
		}
	}
	return s.openGate(ctx, policy, t.Key, searchEvidenceSource, now.Unix())
}

const (
	episodeRulePass = "availability_rule:episodes"
	episodeRule     = 1
)

// judgeOpenEpisodesAgain marks the new episodes that an earlier version opened, some
// of them for a fake copy. Each stays visible until the review of carried openings has
// judged its saved copies, which begins when the stored feed has been read again. After
// a week no copy of an episode is doubted any more.
func (s *Service) judgeOpenEpisodesAgain(ctx context.Context) error {
	if s.episodesRejudged || !s.hasGateTable || !s.hasCatalogTitles || s.feedAgain.due.IsZero() || s.feedAgain.again {
		return nil
	}
	marked := false
	done, err := s.stepRulePass(ctx, episodeRulePass, episodeRule, func(ctx context.Context, tx *sql.Tx, _ string) (string, bool, error) {
		since := s.now().Add(-episodeCopiesDecide)
		rows, err := tx.QueryContext(ctx, `SELECT t.key FROM catalog_titles t WHERE t.type='episode' AND t.release_known=1 AND t.released_ts>? AND t.manual_type=''
 AND EXISTS (SELECT 1 FROM availability_gate g WHERE g.rating_key=t.key AND g.closed=0 AND g.source_id<>'`+ownFileSource+`' AND g.policy NOT LIKE '`+reviewedAgain+`%' LIMIT 1 OFFSET 0)`, since.Unix())
		if err != nil {
			return "", false, err
		}
		keys, err := scanKeys(rows)
		if err != nil || len(keys) == 0 {
			return "", err == nil, err
		}
		marked = true
		source, encoded := s.discoveryKeys(keys)
		_, err = tx.ExecContext(ctx, judgeAgainSQL+"rating_key IN ("+source+")", encoded)
		return "", true, err
	})
	if err != nil {
		return err
	}
	s.episodesRejudged = done
	if marked {
		s.carryReview = gateCarryReview{} // the review begins again with them
	}
	return nil
}

// keepsEpisodeShown reports a refusal of a copy that doesn't take a shown episode away.
// Once shown it stays when its real copy has been forgotten, and a copy whose name says
// nothing says nothing against it. An episode that an earlier version opened goes only
// when every copy was surely posted too early to be real; the owner's settings take away
// what they always did.
func keepsEpisodeShown(reason string, again bool) bool {
	if again {
		return reason != "" && reason != releasepolicy.PostedBeforeBroadcast
	}
	return releasepolicy.DoubtedReason(reason) || reason == releasepolicy.PackWithoutList || strings.Contains(reason, "mismatch")
}

// surelyWithoutCopy reports a saved copy that speaks against an open episode: it came
// before the day. Of a series whose other titles were never read a real copy can be here
// under one of them, tied to nothing. That it has none isn't stored, so without any it
// counts as never read.
func surelyWithoutCopy(t *core.Title, r core.Release) bool {
	return len(t.ShowAlternativeTitles) > 0 && releasepolicy.SurelyBeforeItsDay(t, r)
}

// forgetPlayableEpisode gives an episode that isn't shown any more its listed day back.
func (s *Service) forgetPlayableEpisode(ctx context.Context, key core.RatingKey) error {
	c, ok := s.d.Catalog.(interface {
		ForgetPlayableEpisode(context.Context, core.RatingKey) error
	})
	if !ok || key.Kind() != core.KindEpisode {
		return nil
	}
	return c.ForgetPlayableEpisode(ctx, key)
}

// copiesDecide reports that a title shown before a check is still checked, and goes
// when its copies are missing. An episode that has been out for longer stays: a new
// search finds other copies than the few that are saved.
func copiesDecide(t *core.Title, now time.Time) bool {
	return t.Type != core.TypeEpisode || t.Released.IsZero() || now.Before(t.Released.Add(episodeCopiesDecide))
}

// episodeCopiesDecide covers the time in which an episode's copies are doubted, with
// two days for the clocks of the world.
var episodeCopiesDecide = releasepolicy.DefaultEpisodeRule.Settled + 48*time.Hour

// awaitsCopy reports an episode that a copy can show. Without any date it needs one,
// too.
func (input discoverySnapshot) awaitsCopy(t core.Title) bool {
	return input.evidenceEligible(t) || t.Type == core.TypeEpisode && t.Released.IsZero() && t.ManualType == "" &&
		t.Key.Kind() == core.KindEpisode && input.availability.ModeFor(hiddenShows) == config.ModePlayable
}

const (
	// freshCopyAge is how long a missing copy can still be on its way: it is being
	// posted, or hasn't reached the server's provider.
	freshCopyAge = 6 * time.Hour
	// freshCopyLooks after 5, 10, 20 and 40 minutes come before the long rests.
	freshCopyLooks = 4
)

func copyAge(q queued, r core.Release, now time.Time) time.Duration {
	posted := releasepolicy.PostedAt(r)
	if posted.IsZero() {
		posted = time.Unix(q.firstSeen, 0)
	}
	return now.Sub(posted)
}

func freshCopy(q queued, r core.Release, now time.Time) bool {
	return q.attempts < freshCopyLooks && copyAge(q, r, now) < freshCopyAge
}

// missingCopyRest is when a missing copy is looked for again. One that is gone seldom
// comes back, and each look costs one of the day: after 1, 4 and 16 hours, then daily.
func missingCopyRest(q queued, r core.Release, now time.Time) time.Duration {
	if freshCopy(q, r, now) {
		return 5 * time.Minute << q.attempts
	}
	looks := q.attempts
	if copyAge(q, r, now) < 24*time.Hour {
		looks = max(0, looks-freshCopyLooks) // the first ones were the quick ones
	}
	return min(time.Hour<<min(2*looks, 5), 24*time.Hour)
}

// seenCopy is the copy as it is judged. For an episode without any date the age of the
// copy alone tells that it is out, and one without a posting time counts from when this
// server first saw it. Otherwise its episode would never show.
func seenCopy(t *core.Title, r core.Release, q queued) core.Release {
	if t.Type == core.TypeEpisode && t.Released.IsZero() && t.EpisodeAirDate.IsZero() && releasepolicy.PostedAt(r).IsZero() {
		r.PubDate = time.Unix(q.firstSeen, 0)
	}
	return r
}

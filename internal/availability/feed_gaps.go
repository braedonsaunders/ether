package availability

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a feed doesn't tell.
//
// An indexer can post more than may be asked of it, or have no older pages than its
// newest. What it posted in between nobody tells about, and an episode whose only copy
// lies there stayed hidden. So while a feed has such a gap, and after it was given up,
// the hidden titles that may lie in it are searched for within the same allowance as on
// a server without a feed. None of them shows by its date, and a server whose feeds tell
// everything searches for nothing.
const (
	// feedGapRest is how long a feed is given to fill a gap by itself.
	feedGapRest = 6 * time.Hour
	// feedGapWindow is how long after its day an episode is searched for.
	feedGapWindow = seasonRevisitWindow
	// feedGapCalm is how long after a start nothing is searched for: other things are
	// more urgent then, and a feed may still fill its gap.
	feedGapCalm = time.Hour
	// lateCopy is how long after its day an episode's copy is still expected.
	lateCopy = 24 * time.Hour
	// skippedLookRest is how long a title isn't searched for again because of yet
	// another gap.
	skippedLookRest = 24 * time.Hour
	// usualHourSpare is what is added to the hour at which a series' copies come, and
	// usualHour that hour after 00:00 UTC of the date where nobody knows it.
	usualHourSpare = 3 * time.Hour
	usualHour      = 9 * time.Hour

	// feedGapSpare is how long before it was noticed a gap can have begun: since the
	// last look at the feed.
	feedGapSpare = 2 * time.Hour
	// feedGapLongest is how far back one gap after another can reach. Without an end a
	// feed that loses something at every look would have titles searched for for months.
	feedGapLongest = 14 * 24 * time.Hour

	// Behind each stands the kind of title.
	feedSkippedKey     = "availability_feed_skipped:"
	feedSkippedFromKey = "availability_feed_skipped_from:"
)

// feedGap is what the feeds haven't told.
type feedGap struct {
	from    time.Time // everything posted before was told
	skipped time.Time // when a gap was given up last
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// tells reports a feed with releases of that kind.
func tells(f core.ReleaseFeed, kind core.MediaType) bool {
	return f.Supported && (len(f.MediaTypes) == 0 || slices.Contains(f.MediaTypes, kind))
}

// noteSkipped stores that a feed's gap was given up. What an earlier one has lost may not
// have been searched for yet, so the two become one that begins with the first.
func (s *Service) noteSkipped(ctx context.Context, f core.ReleaseFeed, from time.Time) error {
	if !s.hasCatalogTitles {
		return nil
	}
	if from.IsZero() {
		from = s.now()
	}
	now := s.now()
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeEpisode} {
		if !tells(f, kind) {
			continue
		}
		begin := from.Add(-feedGapSpare)
		if now.Sub(readStamp(ctx, s.db, feedSkippedKey+string(kind))) < feedGapWindow {
			before := readStamp(ctx, s.db, feedSkippedFromKey+string(kind))
			if before = later(before, now.Add(-feedGapLongest)); before.Before(begin) {
				begin = before
			}
		}
		if err := s.writeStamp(ctx, feedSkippedFromKey+string(kind), begin); err != nil {
			return err
		}
		if err := s.writeStamp(ctx, feedSkippedKey+string(kind), now); err != nil {
			return err
		}
	}
	return nil
}

// feedGap reports whether the feeds miss copies of a kind of title: one of them has a gap
// that stays open, or had one that was given up in the last days.
func (s *Service) feedGap(ctx context.Context, input discoverySnapshot, kind core.MediaType) (gap feedGap, ok bool, err error) {
	if skipped := readStamp(ctx, s.db, feedSkippedKey+string(kind)); input.now.Sub(skipped) < feedGapWindow {
		gap.skipped, gap.from, ok = skipped, readStamp(ctx, s.db, feedSkippedFromKey+string(kind)), true
	}
	rows, err := s.db.QueryContext(ctx, `SELECT source_id,generation,CASE WHEN synced_at>0 THEN synced_at ELSE catchup_started END FROM availability_feeds WHERE gap<>0 AND catchup_started>0 AND catchup_started<=?
 AND (catchup_target<>? OR catchup_bridge<>'')`, input.now.Add(-feedGapRest).Unix(), bootstrapTarget)
	if err != nil {
		return feedGap{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var source, generation string
		var started int64
		if err := rows.Scan(&source, &generation, &started); err != nil {
			return feedGap{}, false, err
		}
		f, known := input.sources.byID[source]
		if !known || !tells(f, kind) || f.Generation != generation || !selected(input.availability.IndexerIDs, source) {
			continue
		}
		if from := time.Unix(started, 0).Add(-feedGapSpare); !ok || from.Before(gap.from) {
			gap.from = from
		}
		ok = true
	}
	return gap, ok, rows.Err()
}

// searchMissed looks for hidden titles that may lie in a feed's gap. s.dueMu is held.
func (s *Service) searchMissed(ctx context.Context, input discoverySnapshot) error {
	d := &s.due
	gap, ok, err := s.feedGap(ctx, input, core.TypeEpisode)
	if err != nil || !ok {
		d.missingFrom = time.Time{}
		return err
	}
	if d.missingFrom.IsZero() {
		d.missingFrom = input.now
	}
	if input.now.Sub(d.missingFrom) < feedGapCalm || input.now.Before(d.usedUpUntil) {
		return nil
	}
	s.noteDueDay(input.now)
	titles, err := s.missedEpisodes(ctx, input, gap)
	if err != nil || len(titles) == 0 {
		return err
	}
	others, err := s.searchesLeftForOthers(ctx, input)
	if err != nil {
		return err
	}
	_, err = s.searchInTurn(ctx, input.now, titles, others)
	return err
}

// missedEpisodes are the seasons to search for, those somebody waits for first.
func (s *Service) missedEpisodes(ctx context.Context, input discoverySnapshot, gap feedGap) ([]dueTitle, error) {
	input.episodeGateCutoff = later(input.episodeGateCutoff, input.now.Add(-feedGapWindow))
	due, err := s.dueSeasons(ctx, input)
	if err != nil {
		return nil, err
	}
	var waited []core.RatingKey
	for _, season := range due {
		if season.waitedFor {
			waited = append(waited, season.show)
		}
	}
	hours, err := s.usualHours(ctx, input, waited)
	if err != nil {
		return nil, err
	}
	type turn struct {
		title dueTitle
		rank  int
	}
	var turns []turn
	for _, season := range due {
		usual, known := hours[season.show]
		if !known {
			usual = usualHour
		}
		looks, asked := 0, input.now.Sub(season.asked)
		for _, ep := range season.episodes {
			looks = max(looks, gapLook(season, ep, input.now, gap, usual+usualHourSpare, asked))
		}
		if looks == 0 {
			continue
		}
		rank := 2 - looks // what was never searched for goes first
		if !season.waitedFor {
			rank += 2
		}
		turns = append(turns, turn{s.dueTitle(input, season), rank})
	}
	slices.SortStableFunc(turns, func(a, b turn) int { return cmp.Compare(a.rank, b.rank) })
	titles := make([]dueTitle, len(turns))
	for i, turn := range turns {
		titles[i] = turn.title
	}
	return titles, nil
}

// gapLook says whether it is an episode's turn: 2 for the first look at it, 1 for a
// further one, 0 for none. There are at most three looks, on the day itself for what
// somebody waits for, when the day is over and six hours later, and one more a day after
// a gap was given up.
func gapLook(season dueSeason, ep dueEpisode, now time.Time, gap feedGap, usual, rested time.Duration) int {
	end := ep.day.End
	if end.Add(lateCopy).Before(gap.from) {
		return 0 // its copies were told
	}
	first := end
	if day := ep.date.UTC().Truncate(24 * time.Hour).Add(usual); season.waitedFor && day.Before(end) {
		first = later(day, ep.day.Start)
	}
	due := func(at time.Time) bool { return !now.Before(at) && season.asked.Before(at) }
	switch {
	case due(first):
		return 2
	case due(end):
		return 1
	case due(end.Add(seasonRevealCooldown)) && rested >= seasonRevealCooldown:
		return 1
	case !now.Before(end) && due(gap.skipped) && rested >= skippedLookRest:
		return 1
	}
	return 0
}

// usualHours is how long after 00:00 UTC of their date the last episodes of some series
// were there.
func (s *Service) usualHours(ctx context.Context, input discoverySnapshot, shows []core.RatingKey) (map[core.RatingKey]time.Duration, error) {
	all := map[core.RatingKey][]int64{}
	for chunk := range slices.Chunk(shows, 500) {
		source, encoded := s.discoveryKeys(chunk)
		rows, err := s.db.QueryContext(ctx, `SELECT e.show_key,g.first_playable_at-e.released_ts FROM catalog_titles e JOIN availability_gate g ON g.rating_key=e.key
 WHERE e.show_key IN (`+source+`) AND e.type='episode' AND e.release_known=1 AND e.released_ts>? AND e.released_ts<=? AND g.policy=? AND g.closed=0`,
			encoded, input.now.Add(-waitedForAge).Unix(), input.now.Unix(), input.gatePolicy)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var show core.RatingKey
			var after int64
			if err := rows.Scan(&show, &after); err != nil {
				rows.Close()
				return nil, err
			}
			if after >= 0 && after < int64(2*24*time.Hour/time.Second) {
				all[show] = append(all[show], after)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	out := make(map[core.RatingKey]time.Duration, len(all))
	for show, hours := range all {
		slices.Sort(hours)
		out[show] = time.Duration(hours[len(hours)/2]) * time.Second
	}
	return out, nil
}

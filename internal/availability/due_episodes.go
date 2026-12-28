package availability

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
)

// Search-only servers.
//
// Add-ons and some indexers can only be searched: nobody tells Ether that a new
// episode is there. So it looks for due episodes itself, a season at a time within the
// daily allowance, where a copy can be: for what somebody waits for from the beginning
// of the episode's day, for everything else once that day is over where the series is
// made. A real copy shows the episode. With none found it shows two days after the
// date, or it would be hidden for ever.
const (
	// dueEpisodesShow is when a due episode shows without a copy, after 00:00 UTC of
	// its date: a day after that day is over.
	dueEpisodesShow = 48 * time.Hour
	// dueSeasonsPerRound and dueSearchesTime keep a round of searches short.
	dueSeasonsPerRound = 4
	dueSearchesTime    = 45 * time.Second
	// openedSeasonRest is how long a season that somebody opened isn't searched again
	// for them.
	openedSeasonRest = 30 * time.Minute
	// searchesUsedUpRest is how long nothing is searched after the day's searches were
	// used up. Then due episodes show once their day is over.
	searchesUsedUpRest = time.Hour
	// searchOutageRest is how long nothing is searched after no source has answered.
	searchOutageRest = 20 * time.Minute
	// dueEpisodesMax bounds the due episodes read at once, the most popular first.
	dueEpisodesMax = 5000
	// waitedForAge is how long ago somebody can have watched a series for its next
	// episode to go first.
	waitedForAge = 60 * 24 * time.Hour
	// noFeedFor is how long a server has been without a feed before it counts as one:
	// what is noted then stays, and an indexer can be off for an evening.
	noFeedFor = 3 * 24 * time.Hour
	// shownDatesRest and shownDatesRetry are when a server that doesn't note the dates
	// itself reads them again, and after a reading that failed.
	shownDatesRest  = time.Minute
	shownDatesRetry = 10 * time.Second
)

// searchesForEpisodes reports a server that finds new episodes only by searching.
func (s *Service) searchesForEpisodes(a config.Availability, tvFeed bool) bool {
	return !tvFeed && s.canSearchForEpisodes(a)
}

func (s *Service) canSearchForEpisodes(a config.Availability) bool {
	return s.d.Search != nil && s.hasGateTable && s.hasCatalogTitles && a.Monitor && a.ModeFor(hiddenShows) == config.ModePlayable
}

// dueEpisodesCutoff is the date up to which episodes show without a copy. What was
// visible when the server first judged by copies stays.
func (s *Service) dueEpisodesCutoff(now time.Time) time.Time {
	cutoff := now.Add(-dueEpisodesShow).Truncate(time.Hour)
	if since := time.Unix(s.dueEpisodesSince.Load(), 0); since.After(cutoff) {
		cutoff = since
	}
	return cutoff
}

// keepShownByDate notes, once an hour, up to which date episodes show on a server
// without a feed. When a feed is added they stay: nobody looked for a copy of them, so
// a missing one says nothing.
func (s *Service) keepShownByDate(ctx context.Context) error {
	input := s.discoverySnapshot()
	if !s.hasGateTable || !s.hasCatalogTitles || input.availability.ModeFor(hiddenShows) != config.ModePlayable {
		return nil
	}
	if s.noFeedSince == nil {
		stored := readStamp(ctx, s.db, noFeedSinceKey)
		s.noFeedSince = &stored
	}
	since := input.now
	if input.tvFeed {
		since = time.Time{}
	}
	if input.tvFeed != s.noFeedSince.IsZero() {
		if err := s.writeStamp(ctx, noFeedSinceKey, since); err != nil {
			return err
		}
		s.noFeedSince = &since
	}
	cutoff := s.dueEpisodesCutoff(input.now)
	if input.tvFeed || input.now.Sub(*s.noFeedSince) < noFeedFor || !cutoff.After(s.gateCutoff()) {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE availability_episode_gate SET cutoff_ts=? WHERE id=1 AND cutoff_ts<?`, cutoff.Unix(), cutoff.Unix()); err != nil {
		return err
	}
	s.episodeGateCutoff.Store(cutoff.Unix())
	return nil
}

// gateCutoff is the date up to which episodes never need a copy.
func (s *Service) gateCutoff() time.Time { return time.Unix(s.episodeGateCutoff.Load(), 0) }

// shownDatesRead is when the dates up to which episodes show were read last, and
// whether there was a feed then.
type shownDatesRead struct {
	at   time.Time
	feed bool
}

// refreshShownDates has those dates read again. Of several servers on one database only
// one notes them, so the others ask every minute, behind the page that is being opened:
// it goes by the dates that are there. Only when a feed has come or gone are they wrong,
// and read first.
func (s *Service) refreshShownDates(now time.Time, tvFeed bool) {
	last := s.shownDatesRead.Load()
	switch {
	case !s.d.Clustered:
		return // it has noted them itself
	case last == nil: // read a moment ago, at the start
		s.shownDatesRead.CompareAndSwap(nil, &shownDatesRead{now, tvFeed})
	case last.feed != tvFeed:
		s.shownDatesMu.Lock()
		defer s.shownDatesMu.Unlock()
		if s.shownDatesRead.Load().feed != tvFeed {
			s.readShownDates(context.Background(), now, tvFeed)
		}
	case now.Sub(last.at).Abs() >= shownDatesRest && s.shownDatesMu.TryLock():
		if !s.visibilityMu.TryLock() {
			s.shownDatesMu.Unlock()
			return // the next page asks
		}
		defer s.visibilityMu.Unlock()
		if s.closed {
			s.shownDatesMu.Unlock()
			return
		}
		s.bg.Go(func() {
			defer s.shownDatesMu.Unlock()
			s.readShownDates(s.bgCtx, now, tvFeed)
		})
	}
}

func (s *Service) readShownDates(ctx context.Context, now time.Time, tvFeed bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cutoff, since, err := s.storedShownDates(ctx)
	if err != nil {
		now = now.Add(shownDatesRetry - shownDatesRest)
	}
	if cutoff > s.episodeGateCutoff.Load() {
		s.episodeGateCutoff.Store(cutoff)
	}
	if since != 0 {
		s.dueEpisodesSince.Store(since)
	}
	s.shownDatesRead.Store(&shownDatesRead{now, tvFeed})
}

func (s *Service) readStoredDates(ctx context.Context) (cutoff, since int64, err error) {
	if err := s.db.QueryRowContext(ctx, `SELECT cutoff_ts FROM availability_episode_gate WHERE id=1`).Scan(&cutoff); err != nil {
		return 0, 0, err
	}
	if s.hasCatalogTitles {
		if at := readStamp(ctx, s.db, dueEpisodesSinceKey); !at.IsZero() {
			since = at.Unix()
		}
	}
	return cutoff, since, ctx.Err()
}

type dueEpisode struct {
	key  core.RatingKey
	day  releasepolicy.EpisodeDay
	date time.Time
}

type dueSeason struct {
	key, show core.RatingKey
	episodes  []dueEpisode
	waitedFor bool
	// asked is when the season was searched last, zero when never for these episodes.
	asked time.Time
}

// dueSearches is the state of the searches of a server without a feed; guarded by
// Service.dueMu.
type dueSearches struct {
	pausedUntil time.Time // nothing is searched: an outage, or a source asked for it
	usedUpUntil time.Time // the day's searches are used up
	waitedFor   []core.RatingKey
	waitedUntil time.Time
	saved       bool // since when episodes need a copy
	day         string
	seasons     int
	waited      int
	usedUpAt    time.Time
	missingFrom time.Time // since when it is known that feeds miss copies
	asked       int       // searches of this round
	// films searched for on this day, and since when it is known that feeds miss theirs
	films            int
	filmsMissingFrom time.Time
}

// SearchDueEpisodes looks for the episodes whose day has begun and that no copy shows
// yet, on a server without a feed. It asks for at most seasonRevealHourlyMax seasons an
// hour, and for each again after seasonRevealCooldown. Where feeds miss copies it looks
// for what may lie in the gap, and for films with what the episodes leave of a round.
func (s *Service) SearchDueEpisodes(ctx context.Context) error {
	if !s.dueMu.TryLock() {
		return nil
	}
	defer s.dueMu.Unlock()
	input := s.discoverySnapshot()
	s.due.asked = 0
	if err := s.searchDueEpisodes(ctx, input); err != nil {
		return err
	}
	return s.searchMissedFilms(ctx, input)
}

// searchDueEpisodes is the episodes' part of a round. s.dueMu is held.
func (s *Service) searchDueEpisodes(ctx context.Context, input discoverySnapshot) error {
	if !input.searchesForEpisodes {
		if !s.canSearchForEpisodes(input.availability) {
			return nil
		}
		return s.searchMissed(ctx, input)
	}
	s.saveDueEpisodesSince(ctx)
	s.noteDueDay(input.now)
	due, err := s.dueSeasons(ctx, input)
	if err != nil || len(due) == 0 {
		return err
	}
	if input.now.Before(s.due.usedUpUntil) {
		return s.showByDate(ctx, input, due)
	}
	// Half of the day's searches is kept for what somebody waits for.
	others, err := s.searchesLeftForOthers(ctx, input)
	if err != nil {
		return err
	}
	if !others {
		if err := s.showByDate(ctx, input, slices.DeleteFunc(slices.Clone(due), func(season dueSeason) bool { return season.waitedFor })); err != nil {
			return err
		}
	}
	var titles []dueTitle
	for _, season := range lookFor(due, input.now) {
		titles = append(titles, s.dueTitle(input, season))
	}
	usedUp, err := s.searchInTurn(ctx, input.now, titles, others)
	if err != nil || !usedUp {
		return err
	}
	return s.showByDate(ctx, input, due)
}

// dueTitle is a title whose turn it is to be searched for.
type dueTitle struct {
	key       core.RatingKey
	waitedFor bool
	asked     time.Time // when it was searched for last
	search    func(ctx context.Context, deadline time.Time) (dueAnswer, error)
}

func (s *Service) dueTitle(input discoverySnapshot, season dueSeason) dueTitle {
	return dueTitle{season.key, season.waitedFor, season.asked, func(ctx context.Context, deadline time.Time) (dueAnswer, error) {
		return s.searchDueSeason(ctx, input, season.key, season.waitedFor, deadline)
	}}
}

// searchInTurn searches for titles in their order, as many as one round and the hour
// allow, and without others only for what somebody waits for. It reports that the day's
// searches are used up.
func (s *Service) searchInTurn(ctx context.Context, now time.Time, titles []dueTitle, others bool) (usedUp bool, err error) {
	d := &s.due
	if now.Before(d.pausedUntil) {
		return false, nil
	}
	deadline := time.Now().Add(dueSearchesTime)
	for _, title := range titles {
		if !title.waitedFor && !others {
			continue
		}
		if d.asked >= dueSeasonsPerRound || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		claimed, err := s.claimDueSearch(ctx, title.key, now)
		if err != nil || !claimed {
			return false, err // the hour's searches are made
		}
		d.asked++
		answer, err := title.search(ctx, deadline)
		if err != nil {
			return false, err
		}
		if answer.missing {
			// Nobody has looked, so the title keeps its turn.
			if err := s.returnDueSearch(ctx, title.key, title.asked); err != nil {
				return false, err
			}
			d.pausedUntil = answer.again
			if answer.usedUp {
				d.usedUpUntil, d.pausedUntil = now.Add(searchesUsedUpRest), time.Time{}
				if d.usedUpAt.IsZero() {
					d.usedUpAt = now
				}
			}
			return answer.usedUp, nil
		}
		if title.key.Kind() == core.KindMovie {
			d.films++
			continue
		}
		d.seasons++
		if title.waitedFor {
			d.waited++
		}
	}
	return false, nil
}

// lookFor are the seasons whose turn it is, in their order: what somebody waits for
// from the beginning of the day and every six hours; the others when the day is over,
// and once more six hours later. Within both, what nobody has asked for yet goes before
// the repeats, else popular series without a copy would take every turn.
func lookFor(due []dueSeason, now time.Time) []dueSeason {
	turn := func(season dueSeason) int {
		rested := now.Sub(season.asked) >= seasonRevealCooldown
		first, again := false, false
		for _, ep := range season.episodes {
			from := ep.day.End
			if season.waitedFor {
				from = ep.day.Start
			}
			switch {
			case now.Before(from):
			case season.asked.Before(from):
				first = true
			case rested && (season.waitedFor || season.asked.Before(from.Add(seasonRevealCooldown))):
				again = true
			}
		}
		switch {
		case season.waitedFor && first:
			return 0
		case season.waitedFor && again:
			return 1
		case first:
			return 2
		case again:
			return 3
		}
		return 4
	}
	out := slices.DeleteFunc(slices.Clone(due), func(season dueSeason) bool { return turn(season) == 4 })
	slices.SortStableFunc(out, func(a, b dueSeason) int { return turn(a) - turn(b) })
	return out
}

func dueEpisodesSQL(where string) string {
	return `FROM catalog_titles e LEFT JOIN catalog_titles series ON series.key=e.show_key
 WHERE e.type='episode' AND e.release_known=1 AND e.released_ts>? AND e.released_ts<=? AND e.adult=0 AND e.manual_type='' AND NOT ` +
		store.AvailabilityGateVisibleSQL("e.key") + where
}

// dueSeasons are the seasons with an episode that is listed for now and that no copy
// shows yet, the most popular first.
func (s *Service) dueSeasons(ctx context.Context, input discoverySnapshot) ([]dueSeason, error) {
	waited, err := s.waitedForShows(ctx, input.now)
	if err != nil {
		return nil, err
	}
	waits := keySet(waited)
	type row struct {
		key, show core.RatingKey
		title     core.Title
	}
	var found []row
	seen := map[core.RatingKey]bool{}
	read := func(where string, args ...any) error {
		// A day begins up to half a day before 00:00 UTC of its date.
		args = append([]any{input.episodeGateCutoff.Unix(), input.now.Add(12 * time.Hour).Unix(), input.gatePolicy}, args...)
		rows, err := s.db.QueryContext(ctx, `SELECT e.key,e.show_key,e.released_ts,e.language,COALESCE(series.language,'') `+dueEpisodesSQL(where)+
			` ORDER BY COALESCE(series.popularity,0) DESC,e.show_key,e.key LIMIT ?`, append(args, dueEpisodesMax)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r row
			var released int64
			var language, series string
			if err := rows.Scan(&r.key, &r.show, &released, &language, &series); err != nil {
				return err
			}
			if !seen[r.key] {
				seen[r.key] = true
				r.title = core.Title{Type: core.TypeEpisode, Released: time.Unix(released, 0).UTC(), Language: cmp.Or(series, language)}
				found = append(found, r)
			}
		}
		return rows.Err()
	}
	if len(waited) > 0 {
		source, encoded := s.discoveryKeys(waited)
		if err := read(` AND e.show_key IN (`+source+`)`, encoded); err != nil {
			return nil, err
		}
	}
	if err := read(``); err != nil || len(found) == 0 {
		return nil, err
	}
	shows := map[core.RatingKey]bool{}
	for _, r := range found {
		shows[r.show] = true
	}
	countries, err := s.madeIn(ctx, slices.Collect(maps.Keys(shows)))
	if err != nil {
		return nil, err
	}
	asked, err := s.dueSearchesMade(ctx, input.now)
	if err != nil {
		return nil, err
	}
	var out []dueSeason
	at := map[core.RatingKey]int{}
	for _, r := range found {
		season := r.key.Parent()
		if r.key.Allocated() {
			title, err := s.d.Catalog.CachedTitle(ctx, r.key)
			if err != nil || title == nil || title.ParentKey == 0 {
				continue
			}
			season = title.ParentKey
		}
		i, ok := at[season]
		if !ok {
			i, at[season] = len(out), len(out)
			out = append(out, dueSeason{key: season, show: r.show, waitedFor: waits[r.show], asked: asked[season]})
		}
		out[i].episodes = append(out[i].episodes, dueEpisode{r.key, releasepolicy.EpisodeDayFor(&r.title, releasepolicy.EpisodeFacts{Countries: countries[r.show]}), r.title.Released})
	}
	return out, nil
}

func (s *Service) madeIn(ctx context.Context, shows []core.RatingKey) (map[core.RatingKey][]string, error) {
	out := make(map[core.RatingKey][]string, len(shows))
	for chunk := range slices.Chunk(shows, 500) {
		source, encoded := s.discoveryKeys(chunk)
		rows, err := s.db.QueryContext(ctx, `SELECT key,country FROM catalog_countries WHERE key IN (`+source+`) ORDER BY key,country`, encoded)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var show core.RatingKey
			var country string
			if err := rows.Scan(&show, &country); err != nil {
				rows.Close()
				return nil, err
			}
			out[show] = append(out[show], country)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// dueSearchesMade is when each season was searched, as far back as that matters.
func (s *Service) dueSearchesMade(ctx context.Context, now time.Time) (map[core.RatingKey]time.Time, error) {
	out := map[core.RatingKey]time.Time{}
	if !s.hasSeasonRevealTable {
		s.revealMu.Lock()
		defer s.revealMu.Unlock()
		maps.Copy(out, s.revealChecked)
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT season_key,checked_at FROM availability_season_reveal WHERE checked_at>0 AND checked_at>?`, now.Add(-2*dueEpisodesShow).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var season core.RatingKey
		var at int64
		if err := rows.Scan(&season, &at); err != nil {
			return nil, err
		}
		out[season] = time.Unix(at, 0)
	}
	return out, rows.Err()
}

// claimDueSearch takes one of the hour's searches for a season or a film.
func (s *Service) claimDueSearch(ctx context.Context, season core.RatingKey, now time.Time) (bool, error) {
	made, err := s.dueSearchesMade(ctx, now)
	if err != nil {
		return false, err
	}
	hour := 0
	for _, at := range made {
		if at.After(now.Add(-time.Hour)) {
			hour++
		}
	}
	if hour >= seasonRevealHourlyMax || season.Kind() == core.KindMovie && hour >= missedFilmsHour {
		return false, nil
	}
	return true, s.noteDueSearch(ctx, season, now)
}

func (s *Service) noteDueSearch(ctx context.Context, season core.RatingKey, at time.Time) error {
	if !s.hasSeasonRevealTable {
		s.revealMu.Lock()
		defer s.revealMu.Unlock()
		if s.revealChecked == nil {
			s.revealChecked = map[core.RatingKey]time.Time{}
		}
		s.revealChecked[season] = at
		return nil
	}
	var stamp int64
	if !at.IsZero() {
		stamp = at.Unix()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO availability_season_reveal(season_key,checked_at)
 VALUES(?,?) ON CONFLICT(season_key) DO UPDATE SET checked_at=excluded.checked_at`, int64(season), stamp)
	return err
}

// returnDueSearch gives the turn of a season back that nobody has answered.
func (s *Service) returnDueSearch(ctx context.Context, season core.RatingKey, before time.Time) error {
	return s.noteDueSearch(context.WithoutCancel(ctx), season, before)
}

// searchesLeftForOthers reports that less than half of the day's searches is used, at
// one of the sources at least. The other half is for what somebody waits for. What the
// feeds may read is counted by itself.
func (s *Service) searchesLeftForOthers(ctx context.Context, input discoverySnapshot) (bool, error) {
	budgets := s.budgets()
	used := func(resource string) (int64, error) {
		var n int64
		err := s.db.QueryRowContext(ctx, `SELECT used FROM availability_budget WHERE day=? AND resource=?`, input.now.UTC().Format(time.DateOnly), resource).Scan(&n)
		if errors.Is(err, sql.ErrNoRows) {
			err = nil
		}
		return n, err
	}
	any, left := false, false
	var feedsUsed, feedsMay int64
	for _, f := range input.sources.all {
		if !selected(input.availability.IndexerIDs, f.ID) {
			continue
		}
		any = true
		if f.UnlimitedDailyLimit && !input.availability.CustomBudgets() {
			return true, nil
		}
		n, err := used(indexerBucket(f.ID))
		if err != nil {
			return false, err
		}
		may := int64(budgets.IndexerAllowance(f.DailyLimit))
		if f.Supported && f.DailyFeedLimit > 0 {
			pages, err := used(feedPagesBucket(f.ID))
			if err != nil {
				return false, err
			}
			reads := min(may, int64(f.DailyFeedLimit))
			n, may = n-pages, may-reads
			feedsUsed, feedsMay = feedsUsed+pages, feedsMay+reads
		}
		left = left || n*2 < may
	}
	if !any || !left {
		return !any, nil
	}
	total, err := used("feedRequests")
	return (total-feedsUsed)*2 < int64(budgets.FeedRequests)-feedsMay, err
}

// waitedForShows are the series whose next episode somebody waits for: watched or
// opened lately, a favourite or on a watchlist.
func (s *Service) waitedForShows(ctx context.Context, now time.Time) ([]core.RatingKey, error) {
	d := &s.due
	if now.Before(d.waitedUntil) {
		return d.waitedFor, nil
	}
	var titles []core.RatingKey
	read := func(query string, args ...any) error {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		keys, err := scanKeys(rows)
		titles = append(titles, keys...)
		return err
	}
	if s.hasWatchState {
		if err := read(`SELECT DISTINCT rating_key FROM state_watch WHERE last_viewed_at>? LIMIT 20000`, now.Add(-waitedForAge).UnixNano()); err != nil {
			return nil, err
		}
		if err := read(`SELECT DISTINCT i.rating_key FROM state_playlist_markers m JOIN state_playlist_items i ON i.playlist_id=m.playlist_id LIMIT 20000`); err != nil {
			return nil, err
		}
	}
	if s.seasonRevisitsReady(ctx) {
		if err := read(`SELECT season_key FROM availability_season_reveal WHERE engaged_at>?`, now.Add(-seasonFollowWindow).Unix()); err != nil {
			return nil, err
		}
	}
	shows := map[core.RatingKey]bool{}
	var children []core.RatingKey
	for _, key := range titles {
		switch {
		case key.Kind() == core.KindShow:
			shows[key] = true
		case key.Kind() == core.KindSeason || key.Kind() == core.KindEpisode:
			children = append(children, key)
		}
	}
	for chunk := range slices.Chunk(children, 500) {
		source, encoded := s.discoveryKeys(chunk)
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT show_key FROM catalog_titles WHERE key IN (`+source+`) AND show_key<>0`, encoded)
		if err != nil {
			return nil, err
		}
		keys, err := scanKeys(rows)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			shows[key] = true
		}
	}
	d.waitedFor = slices.Sorted(maps.Keys(shows))
	d.waitedUntil = now.Add(10 * time.Minute)
	return d.waitedFor, nil
}

// dueAnswer is how a search ended.
type dueAnswer struct {
	missing bool      // no source has answered
	usedUp  bool      // because the day's searches are used up
	again   time.Time // else when to ask again
}

func dueAnswerFor(found []core.Release, err error, now time.Time) dueAnswer {
	if err == nil || len(found) > 0 {
		return dueAnswer{}
	}
	// A source that asks for a pause is refused like one whose day is used up.
	if at := core.SourceRetryAt(err); at.After(now) {
		return dueAnswer{missing: true, again: earlier(at, now.Add(searchesUsedUpRest))}
	}
	if errors.Is(err, core.ErrBudgetExhausted) {
		return dueAnswer{missing: true, usedUp: true}
	}
	return dueAnswer{missing: true, again: now.Add(searchOutageRest)}
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// searchDueSeason searches for the due episodes of a season and keeps the real copies
// of every episode whose day has begun. The next checks show them. A single due episode
// is asked for by its number: requests are what such a server is short of. waitedFor
// also asks for an episode whose day isn't over. No search begins after the deadline.
func (s *Service) searchDueSeason(ctx context.Context, input discoverySnapshot, season core.RatingKey, waitedFor bool, deadline time.Time) (dueAnswer, error) {
	var none dueAnswer
	all, err := s.seasonEpisodes(ctx, season)
	if err != nil {
		return none, err
	}
	if len(all) == 0 {
		return none, nil
	}
	countries, err := s.madeIn(ctx, []core.RatingKey{all[0].ShowKey})
	if err != nil {
		return none, err
	}
	facts := releasepolicy.EpisodeFacts{Countries: countries[all[0].ShowKey]}
	var keys []core.RatingKey
	for _, ep := range all {
		keys = append(keys, ep.Key)
	}
	open := s.visibleGateKeys(ctx, input.gatePolicy, keys)
	var begun []core.Title
	due := map[core.RatingKey]bool{}
	for _, ep := range all {
		day := releasepolicy.EpisodeDayFor(&ep, facts)
		if ep.Adult || ep.Episode <= 0 || open[ep.Key] || !input.awaitsCopy(ep) || ep.Released.IsZero() || input.now.Before(day.Start) {
			continue
		}
		begun = append(begun, ep)
		if waitedFor || !input.now.Before(day.End) {
			due[ep.Key] = true
		}
	}
	if len(due) == 0 {
		return none, nil
	}
	req, ok := s.seasonRequest(ctx, season, begun)
	if !ok {
		return none, nil
	}
	kept := map[core.RatingKey]bool{}
	keep := func(found []core.Release) error {
		for _, ep := range begun {
			if kept[ep.Key] {
				continue
			}
			real, err := s.keepRealCopies(ctx, input, ep, found)
			if err != nil {
				return err
			}
			kept[ep.Key] = real
		}
		return nil
	}
	if len(due) > 1 {
		found, err := s.searchDue(ctx, input, req, core.Title{Key: season, ShowKey: begun[0].ShowKey, Title: req.Title})
		if answer := dueAnswerFor(found, err, input.now); answer.missing {
			return answer, ctx.Err()
		}
		if err := keep(found); err != nil {
			return none, err
		}
	}
	// Add-ons answer a season with packs only.
	asked := 0
	for _, ep := range begun {
		if !due[ep.Key] || kept[ep.Key] {
			continue
		}
		if asked >= seasonRevealEpisodeSearches || ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		asked++
		ereq := req
		ereq.Episode, ereq.EpisodeTitle, ereq.EpisodeOrder = ep.Episode, ep.Title, ep.EpisodeOrder
		ereq.Released, ereq.Anime, ereq.AbsoluteEpisode = cmp.Or(ep.EpisodeAirDate, ep.Released), ep.IsAnime(), ep.AbsoluteEpisode
		if detector, ok := s.d.Validator.(interface{ EpisodeDateIdentified(*core.Title) bool }); ok {
			ereq.Daily = detector.EpisodeDateIdentified(&ep)
		}
		found, err := s.searchDue(ctx, input, ereq, ep)
		if answer := dueAnswerFor(found, err, input.now); answer.missing {
			return answer, ctx.Err()
		}
		if err := keep(found); err != nil {
			return none, err
		}
	}
	return none, ctx.Err()
}

func (s *Service) unselectedSources(input discoverySnapshot) map[string]bool {
	if len(input.availability.IndexerIDs) == 0 {
		return nil
	}
	skip := map[string]bool{}
	for _, f := range input.sources.all {
		if !selected(input.availability.IndexerIDs, f.ID) {
			skip[f.ID] = true
		}
	}
	return skip
}

// keepRealCopies saves the real copies of an episode for the checks. A link that only
// opens on demand can't be checked beforehand, so it shows the episode as it is, unless
// its add-on says that it would have to be fetched first.
func (s *Service) keepRealCopies(ctx context.Context, input discoverySnapshot, ep core.Title, found []core.Release) (bool, error) {
	source, ok := s.d.Validator.(feedEvaluator)
	if !ok {
		return false, nil
	}
	var rs []core.Release
	for _, r := range found {
		if r.ID != "" && input.usable(r.Protocol) && candidateMayMatchEpisode(r, ep) {
			rs = append(rs, r)
		}
	}
	if len(rs) == 0 {
		return false, nil
	}
	ev, err := source.FeedEvaluation(ctx)
	if err != nil {
		return false, err
	}
	defer ev.Close()
	verdicts, err := ev.Evaluate(core.WithLocalResponse(ctx), &ep, rs)
	if err != nil || len(verdicts) != len(rs) {
		return false, err
	}
	real := false
	for i, r := range rs {
		if verdicts[i].Reason != "" {
			continue
		}
		if unverifiableHTTPStream(r, r.Protocol) {
			if r.OpensOnDemand() && !r.AddonMarkedUncached() && len(r.DebridUncached) == 0 {
				real = true
				if err := s.openUnchecked(ctx, input.gatePolicy, &ep, input.now); err != nil {
					return false, err
				}
			}
			continue
		}
		f, ok := input.sources.of(r)
		if !ok {
			continue
		}
		if err := s.remember(ctx, f, ep, r, input.policy); err != nil {
			return false, err
		}
		s.dueCopies.Add(1)
		real = true
	}
	return real, nil
}

// showByDate shows the due episodes whose day is over where the series is made, as long
// as no search is left today.
func (s *Service) showByDate(ctx context.Context, input discoverySnapshot, due []dueSeason) error {
	var openings []gateOpening
	for _, season := range due {
		for _, ep := range season.episodes {
			if !input.now.Before(ep.day.End) {
				openings = append(openings, gateOpening{key: ep.key, source: searchEvidenceSource})
			}
		}
	}
	if len(openings) == 0 {
		return nil
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.gatePolicy)
	if err != nil {
		return err
	}
	defer finish()
	if _, err := insertGateBatch(ctx, tx, input.gatePolicy, openings, input.now.Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gateChanged()
	return nil
}

// noteDueDay writes one line about the day that has ended.
func (s *Service) noteDueDay(now time.Time) {
	day := now.UTC().Format(time.DateOnly)
	d := &s.due
	if d.day != "" && d.day != day {
		usedUp := "never"
		if !d.usedUpAt.IsZero() {
			usedUp = d.usedUpAt.UTC().Format("15:04")
		}
		s.log.Info("looked for new episodes and films", "day", d.day, "seasons", d.seasons, "films", d.films, "waited_for", d.waited, "searches_used_up", usedUp)
	}
	if d.day != day {
		d.day, d.seasons, d.films, d.waited, d.usedUpAt = day, 0, 0, 0, time.Time{}
	}
}

// searchOpenedSeason looks at once for the due episodes of a season that somebody has
// opened, beside the hourly number and within the same allowance.
func (s *Service) searchOpenedSeason(ctx context.Context, season core.RatingKey) {
	input := s.discoverySnapshot()
	if !input.searchesForEpisodes {
		return
	}
	s.revealMu.Lock()
	last := s.openedSearches[season]
	if !last.IsZero() && input.now.Sub(last) < openedSeasonRest {
		s.revealMu.Unlock()
		return
	}
	if len(s.openedSearches) >= 1024 {
		clear(s.openedSearches)
	}
	if s.openedSearches == nil {
		s.openedSearches = map[core.RatingKey]time.Time{}
	}
	s.openedSearches[season] = input.now
	s.revealMu.Unlock()
	if _, err := s.searchDueSeason(ctx, input, season, true, time.Now().Add(dueSearchesTime)); err != nil && !benign(err) {
		s.log.Debug("opened season not searched", "error", err)
		return
	}
	s.wakeUp()
}

const (
	dueEpisodesSinceKey = "availability_due_episodes_since"
	noFeedSinceKey      = "availability_no_feed_since"
)

func readStamp(ctx context.Context, db *sql.DB, key string) time.Time {
	var raw string
	var stamp int64
	if err := db.QueryRowContext(ctx, `SELECT v FROM catalog_meta WHERE k=?`, key).Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &stamp) != nil {
		return time.Time{}
	}
	return time.Unix(stamp, 0)
}

// writeStamp stores a time, and nothing for none.
func (s *Service) writeStamp(ctx context.Context, key string, at time.Time) error {
	if at.IsZero() {
		_, err := s.db.ExecContext(ctx, `DELETE FROM catalog_meta WHERE k=?`, key)
		return err
	}
	value, _ := json.Marshal(at.Unix())
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, string(value))
	return err
}

// loadDueEpisodesSince reads when this server began to show episodes by their copies
// although it has no feed. The first time it is now, or never for a new server, which
// has shown nothing before. SearchDueEpisodes stores it: the start doesn't wait for
// whoever writes.
func loadDueEpisodesSince(db *sql.DB, now time.Time, fresh bool) (since time.Time, saved bool) {
	if since = readStamp(context.Background(), db, dueEpisodesSinceKey); !since.IsZero() {
		return since, true
	}
	if fresh {
		return time.Unix(0, 0), false
	}
	return time.Unix(now.Unix(), 0), false
}

func (s *Service) saveDueEpisodesSince(ctx context.Context) {
	if s.due.saved {
		return
	}
	value, _ := json.Marshal(s.dueEpisodesSince.Load())
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalog_meta(k,v) VALUES(?,?) ON CONFLICT(k) DO NOTHING`, dueEpisodesSinceKey, string(value))
	s.due.saved = err == nil
}

// lookForOpenedSeason is searchOpenedSeason off the request that opened the season.
func (s *Service) lookForOpenedSeason(season core.RatingKey) {
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed || s.bgCtx.Err() != nil {
		return
	}
	s.seasonRevealWork.Add()
	s.bg.Go(func() {
		defer s.seasonRevealWork.Done()
		s.searchOpenedSeason(s.bgCtx, season)
	})
}

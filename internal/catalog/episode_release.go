package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("catalog_episode_release", "catalog")
	store.Register("catalog_episode_release", 1, `CREATE TABLE catalog_episode_release(key BIGINT PRIMARY KEY, earliest_ts BIGINT NOT NULL);`)
}

// RecordPlayableEpisode remembers actual playable evidence independently of
// metadata refreshes. released_ts is the earliest known effective release date;
// the evidence survives a later linear air date returned by the metadata source.
func (c *Catalog) RecordPlayableEpisode(ctx context.Context, key core.RatingKey, at time.Time) error {
	if key.Kind() != core.KindEpisode || at.IsZero() {
		return nil
	}
	return c.RecordPlayableEpisodes(ctx, []core.RatingKey{key}, at)
}

// RecordPlayableEpisodes records playable evidence for a batch of episodes (and
// their parent season containers) using bounded set-based SQL statements instead
// of one transaction per episode. A transaction takes at most
// titleLockRows of them.
func (c *Catalog) RecordPlayableEpisodes(ctx context.Context, keys []core.RatingKey, at time.Time) error {
	if len(keys) == 0 || at.IsZero() {
		return nil
	}
	if len(keys) > titleLockRows {
		for part := range slices.Chunk(keys, titleLockRows) {
			if err := c.RecordPlayableEpisodes(ctx, part, at); err != nil {
				return err
			}
		}
		return nil
	}
	seen := make(map[core.RatingKey]bool, len(keys)*2)
	targets := make([]core.RatingKey, 0, len(keys)*2)
	addTarget := func(k core.RatingKey) {
		if k > 0 && !seen[k] {
			seen[k] = true
			targets = append(targets, k)
		}
	}
	var episodes []core.RatingKey
	for _, key := range keys {
		if key.Kind() == core.KindEpisode && !seen[key] {
			addTarget(key)
			episodes = append(episodes, key)
		}
	}
	stored, err := c.releaseEpisodeRows(ctx, episodes)
	if err != nil {
		return err
	}
	if err := c.ProjectEpisodeTitles(ctx, stored); err != nil {
		return err
	}
	parents := make(map[core.RatingKey]core.RatingKey, len(stored))
	for _, episode := range stored {
		parents[episode.Key] = episode.ParentKey
	}
	early, err := c.showsNotOutYet(ctx, stored, at)
	if err != nil {
		return err
	}
	for _, show := range early {
		addTarget(show)
	}
	for _, key := range episodes {
		parent := parents[key]
		if parent == 0 {
			parent = key.Parent()
		}
		addTarget(parent)
	}
	if len(targets) == 0 {
		return nil
	}

	write := func(ctx context.Context) error {
		return c.writePlayableEpisodes(ctx, stored, episodes, targets, at.Unix())
	}
	if store.DialectOf(c.db) == store.Postgres {
		// A release date changes the word counts of the search, which every writer of
		// titles shares. PostgreSQL can end one of two that meet there as a deadlock.
		return c.retryCatalogWrite(ctx, write)
	}
	return write(ctx)
}

// showsNotOutYet are the series of regular episodes whose own date is still to come:
// the first episode is out before it, so the series is, too.
func (c *Catalog) showsNotOutYet(ctx context.Context, episodes []core.Title, at time.Time) ([]core.RatingKey, error) {
	var shows []any
	for _, episode := range episodes {
		if episode.Season > 0 && episode.ShowKey != 0 && !slices.Contains(shows, any(int64(episode.ShowKey))) {
			shows = append(shows, int64(episode.ShowKey))
		}
	}
	var out []core.RatingKey
	for chunk := range store.Chunks(shows, 500) {
		rows, err := c.db.QueryContext(ctx, `SELECT key FROM catalog_titles WHERE key IN (`+placeholders(len(chunk))+`) AND type='show' AND (release_known=0 OR released_ts>?)`, append(slices.Clone(chunk), at.Unix())...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, key)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// writePlayableEpisodes is the transaction of RecordPlayableEpisodes, and can run again.
func (c *Catalog) writePlayableEpisodes(ctx context.Context, stored []core.Title, episodes, targets []core.RatingKey, atTS int64) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if store.DialectOf(c.db) == store.Postgres {
		shows := make([]int64, 0, len(stored)+len(episodes))
		for _, episode := range stored {
			shows = append(shows, int64(episode.ShowKey))
		}
		for _, key := range episodes {
			if !key.Allocated() {
				shows = append(shows, int64(core.ShowKey(key.TMDB())))
			}
		}
		titleKeys := make([]int64, 0, len(targets))
		for _, key := range targets {
			titleKeys = append(titleKeys, int64(key))
		}
		if _, err := store.LockCatalogueShows(ctx, tx, shows, titleKeys); err != nil {
			return err
		}
	}

	const batch = 500
	var changed int64
	for chunk := range store.Chunks(targets, batch) {
		var sb strings.Builder
		sb.Grow(64 + len(chunk)*6)
		sb.WriteString(`INSERT INTO catalog_episode_release(key,earliest_ts) VALUES `)
		insertArgs := make([]any, 0, len(chunk)*2)
		updateArgs := make([]any, len(chunk))
		for i, k := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?)")
			insertArgs = append(insertArgs, int64(k), atTS)
			updateArgs[i] = int64(k)
		}
		sb.WriteString(` ON CONFLICT(key) DO UPDATE SET earliest_ts=CASE WHEN excluded.earliest_ts<catalog_episode_release.earliest_ts THEN excluded.earliest_ts ELSE catalog_episode_release.earliest_ts END`)
		if _, err := tx.ExecContext(ctx, sb.String(), insertArgs...); err != nil {
			return err
		}
		// The evidence row supplies a known release date, including Unix zero.
		result, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=(SELECT earliest_ts FROM catalog_episode_release e WHERE e.key=catalog_titles.key),release_epoch=CASE WHEN (SELECT earliest_ts FROM catalog_episode_release WHERE key=catalog_titles.key)=0 THEN 1 ELSE 0 END,browsable=1 WHERE key IN (`+placeholders(len(chunk))+`) AND EXISTS(SELECT 1 FROM catalog_episode_release e WHERE e.key=catalog_titles.key AND (catalog_titles.release_known=0 OR e.earliest_ts<catalog_titles.released_ts))`, updateArgs...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed += n
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if changed > 0 {
		c.writeGen.Add(1)
	}
	return nil
}

// episodeReleaseApplies is applyEpisodeRelease's predicate. Most season and
// episode writes have no verified release; probing first keeps the UPDATE,
// which carries every catalog_titles trigger on released_ts and browsable,
// out of each title write's prepared statements.
const episodeReleaseApplies = `EXISTS(SELECT 1 FROM catalog_episode_release e WHERE e.key=catalog_titles.key AND (catalog_titles.release_known=0 OR e.earliest_ts<catalog_titles.released_ts))`

func applyEpisodeRelease(ctx context.Context, tx *sql.Tx, key core.RatingKey) error {
	var applies int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles WHERE key=? AND `+episodeReleaseApplies, int64(key)).Scan(&applies)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=(SELECT earliest_ts FROM catalog_episode_release WHERE key=?),release_epoch=CASE WHEN (SELECT earliest_ts FROM catalog_episode_release WHERE key=catalog_titles.key)=0 THEN 1 ELSE 0 END,browsable=1 WHERE key=? AND `+episodeReleaseApplies, int64(key), int64(key))
	return err
}

// ResolveEpisode resolves a frontend coordinate to its stable episode key.
func (c *Catalog) ResolveEpisode(ctx context.Context, show core.RatingKey, season, episode int) (core.RatingKey, error) {
	coordinate, err := c.ResolveEpisodeAt(ctx, show, season, episode)
	return coordinate.Key, err
}

func (c *Catalog) releaseEpisodeRows(ctx context.Context, keys []core.RatingKey) ([]core.Title, error) {
	var out []core.Title
	for chunk := range store.Chunks(keys, 200) {
		args := make([]any, len(chunk))
		for i, key := range chunk {
			args[i] = key
		}
		rows, err := c.queryTitlesUnfiltered(ctx, `SELECT `+titleCols+` FROM catalog_titles WHERE type='episode' AND key IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

func layoutSeasonEpisodes(layout EpisodeLayout, number int) []EpisodeCoordinate {
	start := sort.Search(len(layout.Episodes), func(i int) bool { return layout.Episodes[i].Season >= number })
	episodes := layout.Episodes[start:]
	end := sort.Search(len(episodes), func(i int) bool { return episodes[i].Season > number })
	return episodes[:end]
}

func (c *Catalog) releaseTitlesForCoordinates(ctx context.Context, layout EpisodeLayout, coords []EpisodeCoordinate) ([]core.Title, error) {
	keys := make([]core.RatingKey, 0, len(coords))
	for _, ep := range coords {
		keys = append(keys, ep.Key)
	}
	rows, err := c.releaseEpisodeRows(ctx, keys)
	if err != nil {
		return nil, err
	}
	var knownAirDates []core.RatingKey
	now := c.now()
	for _, ep := range coords {
		if !ep.AirDate.IsZero() && ep.AirDate.After(now) {
			knownAirDates = append(knownAirDates, ep.Key)
		}
	}
	evidence, err := c.PlayableEpisodeReleases(ctx, knownAirDates)
	if err != nil {
		return nil, err
	}
	index := make(map[core.RatingKey]core.Title, len(rows))
	for _, t := range rows {
		index[t.Key] = t
	}
	layoutRegular, layoutMaxAbs := 0, 0
	for _, ep := range layout.Episodes {
		if ep.Season > 0 {
			layoutRegular++
			if ep.Absolute > layoutMaxAbs {
				layoutMaxAbs = ep.Absolute
			}
		}
	}
	layoutTotal := max(layoutRegular, layoutMaxAbs)
	var out []core.Title
	for _, ep := range coords {
		t, ok := index[ep.Key]
		if !ok {
			continue
		}
		t.EpisodeOrder, t.EpisodeAirDate = layout.Order, ep.AirDate
		t.ParentKey, t.Season, t.Episode = ep.ParentKey, ep.Season, ep.Episode
		if ep.Absolute > 0 {
			t.AbsoluteEpisode = ep.Absolute
		}
		if layoutTotal > t.ShowEpisodeCount {
			t.ShowEpisodeCount = layoutTotal
		}
		if !ep.AirDate.IsZero() {
			t.Released = ep.AirDate
			if at := evidence[ep.Key]; !at.IsZero() && at.Before(t.Released) {
				t.Released = at
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// SeasonEpisodesAll returns mirrored regular episodes in effective order,
// including unaired episodes, without contacting metadata providers.
func (c *Catalog) SeasonEpisodesAll(ctx context.Context, seasonKey core.RatingKey) ([]core.Title, error) {
	if seasonKey.Kind() != core.KindSeason {
		return nil, nil
	}
	parent, err := c.StoredTitle(ctx, seasonKey)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	showKey := parent.ShowKey
	if showKey == 0 {
		showKey = seasonKey.Parent()
	}
	layout, ok, err := c.CachedEpisodeLayout(ctx, showKey)
	if err != nil || !ok {
		return nil, err
	}
	for number, key := range layout.Seasons {
		if key == seasonKey && number > 0 {
			return c.releaseTitlesForCoordinates(ctx, layout, layoutSeasonEpisodes(layout, number))
		}
	}
	return nil, nil
}

// LatestStartedSeason returns the highest regular effective season with an
// aired episode or verified playable evidence.
func (c *Catalog) LatestStartedSeason(ctx context.Context, showKey core.RatingKey) (core.RatingKey, error) {
	if showKey.Kind() != core.KindShow {
		return 0, nil
	}
	layout, ok, err := c.CachedEpisodeLayout(ctx, showKey)
	if err != nil || !ok {
		return 0, err
	}
	now := c.now()
	started := 0
	var pending []core.RatingKey
	for _, ep := range layout.Episodes {
		if ep.Season > started && !ep.AirDate.IsZero() && !ep.AirDate.After(now) {
			started = ep.Season
		}
	}
	for _, ep := range layout.Episodes {
		if ep.Season > started {
			pending = append(pending, ep.Key)
		}
	}
	evidence, err := c.PlayableEpisodeReleases(ctx, pending)
	if err != nil {
		return 0, err
	}
	for _, ep := range layout.Episodes {
		if at := evidence[ep.Key]; !at.IsZero() && !at.After(now) && ep.Season > started {
			started = ep.Season
		}
	}
	if started == 0 {
		return 0, nil
	}
	return layout.Seasons[started], nil
}

// PlayableEpisodeReleases returns recorded earliest playable timestamps for keys.
func (c *Catalog) PlayableEpisodeReleases(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]time.Time, error) {
	out := make(map[core.RatingKey]time.Time, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	const batch = 500
	for chunk := range store.Chunks(keys, batch) {
		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = int64(k)
		}
		rows, err := c.db.QueryContext(ctx, `SELECT key,earliest_ts FROM catalog_episode_release WHERE key IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, ts int64
			if err := rows.Scan(&k, &ts); err != nil {
				rows.Close()
				return nil, err
			}
			if ts > 0 {
				out[core.RatingKey(k)] = time.Unix(ts, 0).UTC()
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// ForgetPlayableEpisode takes back what a copy said about an episode's day, when the
// copy was a fake or has gone. The episode has its listed day again, and so have its
// season and series if the same copy had moved theirs.
func (c *Catalog) ForgetPlayableEpisode(ctx context.Context, key core.RatingKey) error {
	stored, err := c.releaseEpisodeRows(ctx, []core.RatingKey{key})
	if err != nil || len(stored) == 0 {
		return err
	}
	if err := c.ProjectEpisodeTitles(ctx, stored); err != nil {
		return err
	}
	episode := stored[0]
	parent := cmp.Or(episode.ParentKey, key.Parent())
	write := func(ctx context.Context) error {
		tx, err := c.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if store.DialectOf(c.db) == store.Postgres {
			if _, err := store.LockCatalogueShows(ctx, tx, []int64{int64(episode.ShowKey)}, []int64{int64(key), int64(parent)}); err != nil {
				return err
			}
		}
		var at int64
		if err := tx.QueryRowContext(ctx, `SELECT earliest_ts FROM catalog_episode_release WHERE key=?`, int64(key)).Scan(&at); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		for _, moved := range []core.RatingKey{key, parent, episode.ShowKey} {
			if moved == 0 {
				continue
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM catalog_episode_release WHERE key=? AND earliest_ts=?`, int64(moved), at)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			// A series has no listed day beside its own. Its next refresh sets it.
			if _, err := tx.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=(SELECT p.air_ts FROM catalog_episode_provider_air p WHERE p.key=catalog_titles.key)
 WHERE key=? AND released_ts=? AND EXISTS (SELECT 1 FROM catalog_episode_provider_air p WHERE p.key=catalog_titles.key AND p.air_ts>catalog_titles.released_ts)`, int64(moved), at); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		c.writeGen.Add(1)
		return nil
	}
	if store.DialectOf(c.db) == store.Postgres {
		return c.retryCatalogWrite(ctx, write)
	}
	return write(ctx)
}

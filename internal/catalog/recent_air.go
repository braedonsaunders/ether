package catalog

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// RecentAir returns browsable titles ordered by date added: a movie's release,
// or a show's latest episode already aired. It reads the released and aired
// indexes and stops after a bounded window. It does not refresh metadata.
// offset skips that many titles in the same order. A show with no aired
// episode is omitted. done is true when this window reached the end.
func (c *Catalog) RecentAir(ctx context.Context, typ core.MediaType, offset, limit int) ([]core.Title, bool, error) {
	return c.RecentAirExcluding(ctx, typ, nil, offset, limit)
}

// RecentAirExcluding is RecentAir without the titles in exclude: the
// evidence window's hidden titles, which a viewer never sees, so a page of
// them does not use up the bounded window.
func (c *Catalog) RecentAirExcluding(ctx context.Context, typ core.MediaType, exclude []core.RatingKey, offset, limit int) ([]core.Title, bool, error) {
	return c.recentAir(ctx, typ, exclude, core.Filter{}, offset, limit)
}

// RecentAirFiltered applies an availability decision before selecting the window.
func (c *Catalog) RecentAirFiltered(ctx context.Context, typ core.MediaType, f core.Filter, offset, limit int) ([]core.Title, bool, error) {
	return c.recentAir(ctx, typ, nil, f, offset, limit)
}

func (c *Catalog) recentAir(ctx context.Context, typ core.MediaType, exclude []core.RatingKey, f core.Filter, offset, limit int) ([]core.Title, bool, error) {
	if c == nil || c.db == nil || limit <= 0 {
		return nil, true, nil
	}
	if limit > 64 {
		limit = 64
	}
	if offset < 0 {
		offset = 0
	}
	if offset > 256 {
		return nil, true, nil
	}
	now := c.now().Unix()
	var keys []core.RatingKey
	var added []int64
	var err error
	switch typ {
	case core.TypeMovie:
		keys, added, err = c.recentMovieKeys(ctx, now, exclude, f, offset, limit)
	case core.TypeShow:
		keys, added, err = c.recentShowKeys(ctx, now, exclude, f, offset, limit)
	default:
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if len(keys) == 0 {
		return nil, true, nil
	}
	done := len(keys) < limit
	found, err := c.CachedGetMany(ctx, keys)
	if err != nil {
		return nil, false, err
	}
	out := make([]core.Title, 0, len(keys))
	for i, key := range keys {
		title, ok := found[key]
		if !ok || title.Key != key {
			continue
		}
		if added[i] != 0 {
			title.AddedAt = time.Unix(added[i], 0).UTC()
		}
		out = append(out, title)
	}
	return out, done, nil
}

func init() {
	store.Register("catalog_latest_movie", 1, `CREATE INDEX catalog_titles_latest_movie ON catalog_titles(released_ts DESC,key ASC) WHERE type='movie' AND browsable=1 AND adult=0 AND release_known=1;`)
}

func (c *Catalog) recentMovieKeys(ctx context.Context, now int64, exclude []core.RatingKey, f core.Filter, offset, limit int) ([]core.RatingKey, []int64, error) {
	args := []any{now}
	notIn := ""
	if mc, ma := movieGateSQL("catalog_titles", f, now); mc != "" {
		notIn += ` AND ` + mc
		args = append(args, ma...)
	}
	if f.HiddenMovieSeq != 0 {
		notIn += ` AND NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='movie' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=catalog_titles.key)`
		args = append(args, f.HiddenMovieSeq, f.HiddenMovieSeq)
	}
	if f.DigitalDiscovery && f.HiddenMovieSeq == 0 {
		if f.DigitalDateEvidence {
			notIn += ` AND ((key>=? AND key<?) OR EXISTS (SELECT 1 FROM catalog_home_release dh WHERE dh.key=catalog_titles.key AND dh.checked=1 AND dh.earliest_ts<>0 AND dh.earliest_ts<=?))`
			args = append(args, int64(core.LocalKey(0)), int64(core.LocalKey(0))+1000000000000000, homeReleaseDeadline(time.Unix(now, 0).UTC(), f.HomeReleaseOffsetDays))
		} else {
			notIn += ` AND key>=? AND key<?`
			args = append(args, int64(core.LocalKey(0)), int64(core.LocalKey(0))+1000000000000000)
		}
	}
	// A very long list would pass the statement's variable limit; the
	// caller still filters, so the window only fills slower.
	if len(exclude) > 0 && len(exclude) <= 4000 {
		notIn += ` AND key NOT IN (` + placeholders(len(exclude)) + `)`
		for _, k := range exclude {
			args = append(args, int64(k))
		}
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `SELECT key, released_ts FROM catalog_titles`+c.indexedBy("catalog_titles_latest_movie")+`
WHERE type='movie' AND browsable=1 AND adult=0 AND release_known=1 AND released_ts<=?`+notIn+`
ORDER BY released_ts DESC, key ASC
LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	return scanAirKeys(rows)
}

func (c *Catalog) recentShowKeys(ctx context.Context, now int64, exclude []core.RatingKey, f core.Filter, offset, limit int) ([]core.RatingKey, []int64, error) {
	hidden := ""
	showGate := ""
	args := []any{now}
	if sc, sa := c.showGateSQL("s", f, now); sc != "" {
		showGate = ` AND ` + sc
		args = append(args, sa...)
	}
	if ec, ea := episodeGateSQL("e", f, now); ec != "" {
		hidden += ` AND ` + ec
		args = append(args, ea...)
	}
	if f.HiddenShowSeq != 0 {
		hidden += ` AND NOT EXISTS (SELECT 1 FROM availability_hidden ah WHERE ah.kind='show' AND ah.from_seq<=? AND ah.to_seq>? AND ah.rating_key=e.show_key)`
		args = append(args, f.HiddenShowSeq, f.HiddenShowSeq)
	}
	groupFilter := "show_key<>0"
	var groupArgs []any
	if len(exclude) > 0 {
		membership, keys := c.keyMembership("show_key", true, uniqueRatingKeys(exclude))
		groupFilter += " AND " + membership
		groupArgs = keys
	}
	// Bound the ordered episode walk before grouping. The tie-breaker is
	// the first episode key at the latest date, as in the original feed.
	query := `WITH recent AS MATERIALIZED (
 SELECT e.show_key, e.released_ts, e.key FROM catalog_titles e` + c.indexedBy("catalog_titles_episode_release") + `
 WHERE e.type='episode' AND e.adult=0 AND e.release_known=1 AND e.released_ts<=?
 AND EXISTS (SELECT 1 FROM catalog_titles s WHERE s.key=e.show_key AND s.browsable=1 AND s.adult=0` + showGate + ` LIMIT 1 OFFSET 0)
 ` + hidden + ` ORDER BY e.released_ts DESC, e.key ASC LIMIT ?
), grouped AS (
 SELECT show_key, released_ts, key,
 ROW_NUMBER() OVER (PARTITION BY show_key ORDER BY released_ts DESC, key ASC) AS position
 FROM recent
)
SELECT show_key,released_ts FROM grouped WHERE position=1 AND ` + groupFilter + `
ORDER BY released_ts DESC,key ASC LIMIT ? OFFSET ?`
	// A short prefix usually fills the page. Retry with the existing cap
	// if one series has several recent seasons or a large episode drop.
	target := offset + limit
	maxEpisodes := min(target*40, 4000)
	for bound := min(target*4, maxEpisodes); ; bound = maxEpisodes {
		bind := append(args, bound)
		bind = append(bind, groupArgs...)
		bind = append(bind, limit, offset)
		rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, bind...)
		if err != nil {
			return nil, nil, err
		}
		keys, added, err := scanAirKeys(rows)
		_ = rows.Close()
		if err != nil || len(keys) == limit || bound == maxEpisodes {
			return keys, added, err
		}
	}
}

func scanAirKeys(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) ([]core.RatingKey, []int64, error) {
	var keys []core.RatingKey
	var added []int64
	for rows.Next() {
		var key, aired int64
		if err := rows.Scan(&key, &aired); err != nil {
			return nil, nil, err
		}
		keys = append(keys, core.RatingKey(key))
		added = append(added, aired)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return keys, added, nil
}

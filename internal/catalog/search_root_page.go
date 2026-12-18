package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchRootAdmission compiles the ordinary catalogue predicates against a
// key-driven relation of search hits. A root can match any granted library.
func (c *Catalog) searchRootAdmission(ctx context.Context, filters []core.Filter) (string, []any, error) {
	cfg, now := c.config(), c.now().Unix()
	var alternatives []string
	var args []any
	for _, requested := range filters {
		f := c.viewerPaging(ctx, requested)
		where, values, err := c.browseWhereForCandidates(f, true, browseAllTiers, cfg, now, false, true)
		if err != nil {
			return "", nil, err
		}
		conds := []string{where}
		if policy := c.libraryViewerPolicy(f, f.CatalogViewerID, true); !policy.Passive() {
			shown, policyArgs := c.policySQLShown(f, policy)
			conds = append(conds, shown)
			values = append(values, policyArgs...)
			if c.strictViewer(f.CatalogViewerID, core.CatalogViewerRestricted(ctx)) {
				if unknown := policy.ForDialect(store.DialectOf(c.db)).SQLUndecidable(); unknown != "0=1" {
					conds = append(conds, "NOT (t.detail=0 AND "+unknown+")")
				}
			}
		}
		if !ownedLibrarySource(f) {
			released, releaseArgs := c.searchRootReleaseSQL("t")
			conds = append(conds, released)
			values = append(values, releaseArgs...)
			gate, gateArgs := c.searchGateConds(WithGateFilter(ctx, f), "t")
			if gate != "" {
				conds = append(conds, gate)
				values = append(values, gateArgs...)
			}
			if cfg.ReleaseMode == config.ModeDigital && !f.DigitalDiscovery {
				digital := homeReleaseSQL("t")
				if cfg.ShowUpcomingMovies {
					digital = "(t.type='movie' AND t.release_known=1 AND t.released_ts>?) OR (" + digital + ")"
					values = append(values, now)
				}
				conds = append(conds, "("+digital+")")
				values = append(values, homeReleaseCutoff(c.now()), homeReleaseDeadline(c.now(), cfg.HomeReleaseOffsetDays))
			}
		}
		alternatives = append(alternatives, "("+strings.Join(conds, " AND ")+")")
		args = append(args, values...)
	}
	return "t.adult=0 AND " + searchWithoutAlias("t.key") + " AND (" + strings.Join(alternatives, " OR ") + ")", args, nil
}

func (c *Catalog) searchRootKeySourceSQL() string {
	if store.DialectOf(c.db) == store.Postgres {
		return `SELECT CAST(value->>0 AS BIGINT) AS key, CAST(value->>1 AS INTEGER) AS name_rank,
			CAST(value->>2 AS DOUBLE PRECISION) AS score FROM json_array_elements(CAST(? AS JSON))`
	}
	return "SELECT value->>0 AS key,value->>1 AS name_rank,value->>2 AS score FROM json_each(?)"
}

// readSearchRootPage applies admission to ranked keys before reading any
// display metadata. Native and credited rows share one key and one rank.
func (c *Catalog) readSearchRootPage(ctx context.Context, query string, keys []core.TitleSearchKey, filters []core.Filter, offset, limit int) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	if len(filters) == 0 {
		return page, nil
	}
	where, policyArgs, err := c.searchRootAdmission(ctx, filters)
	if err != nil {
		return page, err
	}
	input := make([][3]any, len(keys))
	for i, row := range keys {
		input[i] = [3]any{row.Key, row.NameRank, row.Score}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return page, err
	}
	credits, creditArgs, err := c.searchCreditRanks(ctx, query)
	if err != nil {
		return page, err
	}
	if len(keys) == 0 && credits == "" {
		return page, nil
	}
	prefix := "WITH native AS (" + c.searchRootKeySourceSQL() + ")"
	union := "SELECT key,name_rank,score,0 AS credited FROM native"
	if credits != "" {
		prefix += ", " + credits
		union += " UNION ALL SELECT key,name_rank,score,1 FROM credit_ranks"
	}
	prefix += ", hits AS (" + union + "), ranks AS (SELECT key,MAX(name_rank) AS name_rank," +
		"MAX(CASE WHEN credited=0 THEN score END) AS native_score,MAX(CASE WHEN credited=1 THEN score END) AS credit_score FROM hits GROUP BY key) "
	args := append([]any{string(raw)}, creditArgs...)
	match := " FROM ranks r JOIN catalog_titles t ON t.key=r.key WHERE " + where
	db := c.metadataReader(ctx)
	countArgs := append(slices.Clone(args), int(core.ExactTitleName))
	countArgs = append(countArgs, policyArgs...)
	if err := db.QueryRowContext(ctx, prefix+"SELECT COUNT(*),COUNT(CASE WHEN r.name_rank=? THEN 1 END)"+match,
		countArgs...).Scan(&page.Total, &page.ExactTitlePrefix); err != nil {
		return page, err
	}
	if limit <= 0 || offset >= page.Total {
		return page, nil
	}
	viewer := int64(0)
	if core.SearchAffinity(ctx) != nil {
		viewer = core.CatalogViewerID(ctx)
	}
	affinitySQL, affinityArgs := searchPageAffinitySQL(viewer)
	ranking := `SELECT t.key,r.name_rank,r.native_score,r.credit_score,t.popularity,` + affinitySQL + ` AS affinity` + match
	score := `CASE WHEN native_score IS NULL THEN credited WHEN credit_score IS NULL THEN native
		WHEN native>credited THEN native ELSE credited END`
	pageSQL := prefix + `, admitted AS MATERIALIZED (` + ranking + `),
		scored AS (
			SELECT key,name_rank,popularity,native_score,credit_score,
			native_score+CASE affinity WHEN 2 THEN 0.06 WHEN 1 THEN 0.04 ELSE 0 END AS native,
			credit_score+CASE affinity WHEN 2 THEN 0.0006 WHEN 1 THEN 0.0003 ELSE 0 END AS credited
			FROM admitted
		)
		SELECT key,` + score + ` AS score FROM scored
		ORDER BY name_rank DESC,score DESC,popularity DESC,key LIMIT ? OFFSET ?`
	args = append(args, affinityArgs...)
	args = append(args, policyArgs...)
	rows, err := store.QueryRead(ctx, db, pageSQL, append(args, limit, max(0, offset))...)
	if err != nil {
		return page, err
	}
	var selected []core.RatingKey
	scores := make(map[core.RatingKey]float64)
	for rows.Next() {
		var key core.RatingKey
		var score float64
		if err := rows.Scan(&key, &score); err != nil {
			rows.Close()
			return page, err
		}
		selected = append(selected, key)
		scores[key] = score
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}
	page.Items, err = c.CachedTitles(ctx, selected)
	if err != nil {
		return page, err
	}
	for i := range page.Items {
		page.Items[i].SearchScore = scores[page.Items[i].Key]
	}
	return page, nil
}

// StoredRootSearchPage uses the key-only reader when this request can be
// answered by the stored title lexicon. The caller keeps the general search
// entry point for sources and query modes not represented by these keys.
func (c *Catalog) StoredRootSearchPage(ctx context.Context, query string, types []core.MediaType, filters []core.Filter, offset, limit int) (core.CanonicalSearchPage, bool, error) {
	if c.TMDBConfigured() || c.tail.cur.Load() != nil ||
		len(c.sourceSearches(slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow))) > 0 {
		return core.CanonicalSearchPage{}, false, nil
	}
	keys, ready := c.RankedSearchRootKeys(query, types)
	if !ready {
		return core.CanonicalSearchPage{}, false, nil
	}

	page, err := c.readSearchRootPage(ctx, query, keys, filters, offset, limit)
	return page, true, err
}

// searchPageAffinitySQL uses the watch-state indexes for the same affinity
// tiers as Familiar. A show inherits activity from its packed or allocated
// episodes, not from its own title key.
func searchPageAffinitySQL(viewer int64) (string, []any) {
	if viewer <= 0 {
		return "0", nil
	}
	packedShow := fmt.Sprintf("t.type='show' AND t.key>=%d AND t.key<%d",
		core.ShowKey(0), core.ShowKey(100_000_000))
	episodeStart := fmt.Sprintf("(%d+(CASE WHEN %s THEN t.key-%d ELSE 0 END)*%d)",
		core.EpisodeKey(0, 0, 0), packedShow, core.ShowKey(0), core.EpisodeKey(1, 0, 0)-core.EpisodeKey(0, 0, 0))
	episodeStride := core.EpisodeKey(1, 0, 0) - core.EpisodeKey(0, 0, 0)
	touched := "(w.view_count>0 OR w.view_offset_ns>0 OR w.user_rating>0)"
	activity := func(viewerOnly bool) string {
		filter := ""
		if viewerOnly {
			filter = " AND w.user_id=?"
		}
		return fmt.Sprintf(`EXISTS (SELECT 1 FROM state_watch w WHERE ((t.type='movie' AND w.rating_key=t.key)
			OR (%s AND w.rating_key>=%s AND w.rating_key<%s+%d))
			AND %s%s
			UNION ALL
			SELECT 1 FROM catalog_allocated_child a JOIN state_watch w ON w.rating_key=a.key
			WHERE t.type='show' AND a.show_key=t.key AND a.kind=%d AND %s%s)`,
			packedShow, episodeStart, episodeStart, episodeStride,
			touched, filter, core.KindEpisode, touched, filter)
	}
	return "CASE WHEN " + activity(true) + " THEN 2 WHEN " + activity(false) + " THEN 1 ELSE 0 END", []any{viewer, viewer}
}

package catalog

import (
	"cmp"
	"context"
	"encoding/json"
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

func (c *Catalog) orderedSearchKeysSQL() string {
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
	prefix := "WITH native AS (" + c.orderedSearchKeysSQL() + ")"
	union := "SELECT key,name_rank,score FROM native"
	if credits != "" {
		prefix += ", " + credits
		union += " UNION ALL SELECT key,name_rank,score FROM credit_ranks"
	}
	prefix += ", hits AS (" + union + "), ranks AS (SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score FROM hits GROUP BY key) "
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
	args = append(args, policyArgs...)
	rows, err := store.QueryRead(ctx, db, prefix+"SELECT t.key,r.score"+match+
		" ORDER BY r.name_rank DESC,r.score DESC,t.popularity DESC,t.key LIMIT ? OFFSET ?",
		append(args, limit, max(0, offset))...)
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
	if affinity := core.SearchAffinity(ctx); affinity != nil && len(keys) > 0 {
		ids := make([]core.RatingKey, len(keys))
		for i, row := range keys {
			ids[i] = row.Key
		}
		known := affinity(ctx, ids)
		for i := range keys {
			keys[i].Score = searchScoreWithAffinity(keys[i].Score, known[keys[i].Key])
		}
		slices.SortStableFunc(keys, func(a, b core.TitleSearchKey) int {
			if byName := cmp.Compare(b.NameRank, a.NameRank); byName != 0 {
				return byName
			}
			return cmp.Compare(b.Score, a.Score)
		})
	}
	page, err := c.readSearchRootPage(ctx, query, keys, filters, offset, limit)
	return page, true, err
}

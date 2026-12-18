package catalog

import (
	"cmp"
	"context"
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
		return `SELECT CAST(value AS BIGINT) AS key, ordinal FROM
			json_array_elements_text(CAST(? AS JSON)) WITH ORDINALITY AS wanted(value, ordinal)`
	}
	return "SELECT value AS key, key+1 AS ordinal FROM json_each(?)"
}

// ReadSearchRootPage applies admission to ranked keys before reading any
// display metadata. Ordinality survives admission and is the page order.
func (c *Catalog) ReadSearchRootPage(ctx context.Context, keys []core.TitleSearchKey, filters []core.Filter, offset, limit int) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	if len(keys) == 0 || len(filters) == 0 {
		return page, nil
	}
	where, args, err := c.searchRootAdmission(ctx, filters)
	if err != nil {
		return page, err
	}
	ids := make([]core.RatingKey, len(keys))
	exactThrough := 0
	for i, key := range keys {
		ids[i] = key.Key
		if i == exactThrough && key.NameRank == core.ExactTitleName {
			exactThrough++
		}
	}
	args = append([]any{ratingKeyJSON(ids)}, args...)
	match := " FROM (" + c.orderedSearchKeysSQL() + ") r JOIN catalog_titles t ON t.key=r.key WHERE " + where
	db := c.metadataReader(ctx)
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(CASE WHEN r.ordinal<=? THEN 1 END)"+match,
		append([]any{exactThrough}, args...)...).Scan(&page.Total, &page.ExactTitlePrefix); err != nil {
		return page, err
	}
	if limit <= 0 || offset >= page.Total {
		return page, nil
	}
	// Keep the ordinal for looking up the relevance already attached to a
	// key. A result can match multiple grants and still appears only once.
	rows, err := store.QueryRead(ctx, db, "SELECT t.key,r.ordinal"+match+" ORDER BY r.ordinal LIMIT ? OFFSET ?",
		append(args, limit, max(0, offset))...)
	if err != nil {
		return page, err
	}
	var selected []core.RatingKey
	scores := make(map[core.RatingKey]float64)
	for rows.Next() {
		var key core.RatingKey
		var ordinal int
		if err := rows.Scan(&key, &ordinal); err != nil {
			rows.Close()
			return page, err
		}
		selected = append(selected, key)
		scores[key] = keys[ordinal-1].Score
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
	people, err := c.peopleSearchMatches(ctx, parseSearchQuery(query), false)
	if err != nil || len(people) > 0 {
		return core.CanonicalSearchPage{}, false, err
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
	page, err := c.ReadSearchRootPage(ctx, keys, filters, offset, limit)
	return page, true, err
}

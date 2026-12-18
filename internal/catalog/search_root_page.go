package catalog

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchRootAdmission compiles the ordinary catalogue predicates against a
// key-driven relation of search hits. A root can match any granted library.
func (c *Catalog) searchRootAdmission(ctx context.Context, filters []core.Filter) (string, []any, error) {
	if len(filters) == 0 {
		return "1=0", nil, nil
	}
	cfg, now := c.config(), c.now().Unix()
	var alternatives []string
	var args []any
	for _, requested := range filters {
		f := c.viewerPaging(ctx, requested)
		// Search credit-name conditions compare the credit as displayed.
		// Browse name lookup uses a person-wide alias index, which can also
		// admit a differently named credit for that same person.
		credits := f.Credits
		if len(credits) > 0 {
			f.Credits = nil
			f.Person = 0
		}
		where, values, err := c.browseWhereForCandidates(f, true, browseAllTiers, cfg, now, false, true)
		if err != nil {
			return "", nil, err
		}
		conds := []string{where}
		for _, credit := range credits {
			predicate, bind := c.searchCreditFilter(credit)
			if predicate != "" {
				conds = append(conds, predicate)
				values = append(values, bind...)
			}
		}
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
		if f.Type == core.TypeSeason || f.Type == core.TypeEpisode {
			parent := core.Filter{
				Type: core.TypeShow, CatalogViewerID: f.CatalogViewerID,
				MaxContentRating: f.MaxContentRating, MinContentRating: f.MinContentRating,
				ContentRatings: f.ContentRatings, ExcludeContentRatings: f.ExcludeContentRatings,
				ExcludeGenres: f.ExcludeGenres, ExcludeKeywords: f.ExcludeKeywords,
				RequireViewerTags: f.RequireViewerTags, ExcludeTags: f.ExcludeTags,
			}
			parentWhere, parentArgs, err := c.browseWhereForCandidates(parent, true, browseAllTiers, cfg, now, false, true)
			if err != nil {
				return "", nil, err
			}
			parentWhere += " AND t.adult=0"
			if rules := c.libraryViewerPolicy(parent, f.CatalogViewerID, true); !rules.Passive() {
				shown, shownArgs := c.policySQLShown(parent, rules)
				parentWhere += " AND " + shown
				parentArgs = append(parentArgs, shownArgs...)
				if c.strictViewer(f.CatalogViewerID, core.CatalogViewerRestricted(ctx)) {
					if unknown := rules.ForDialect(store.DialectOf(c.db)).SQLUndecidable(); unknown != "0=1" {
						parentWhere += " AND NOT (t.detail=0 AND " + unknown + ")"
					}
				}
			}
			conds = append(conds, "EXISTS (SELECT 1 FROM catalog_titles parent WHERE parent.key=t.show_key AND "+
				"EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=parent.key AND "+parentWhere+"))")
			values = append(values, parentArgs...)
			if f.Type == core.TypeSeason {
				conds = append(conds, "(t.child_count>0 OR t.manual_type='season')")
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
func (c *Catalog) readSearchRootPage(ctx context.Context, query string, keys []core.TitleSearchKey, live []core.Title, filters []core.Filter, pluginRanks []core.StoredPluginSearchRank, order core.SearchPageOrder, offset, limit int) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	if len(filters) == 0 && len(pluginRanks) == 0 && len(live) == 0 {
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
	if len(keys) == 0 && credits == "" && len(live) == 0 && len(pluginRanks) == 0 {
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
	nativeMatch := " FROM ranks r JOIN catalog_titles t ON t.key=r.key WHERE " + where
	sortNumber, sortTitle := searchOrderProjection(order)
	admitted := func(affinity string) string {
		union := "SELECT t.key,r.name_rank,r.native_score,r.credit_score,t.popularity," + sortNumber +
			" AS sort_num," + sortTitle + " AS sort_title," + affinity + " AS affinity" + nativeMatch
		for _, source := range pluginRanks {
			union += " UNION ALL SELECT p.key,p.name_rank,p.score,NULL,p.popularity,0.0,'',0 FROM (" + source.SQL + ") p"
		}
		return prefix + ", admitted AS MATERIALIZED (" + union + ") "
	}
	match := " FROM admitted r"
	db := c.metadataReader(ctx)
	liveRanks, err := c.rankLiveSearchRoots(ctx, query, live)
	if err != nil {
		return page, err
	}
	countArgs := append(slices.Clone(args), policyArgs...)
	for _, source := range pluginRanks {
		countArgs = append(countArgs, source.Args...)
	}
	countArgs = append(countArgs, int(core.ExactTitleName))
	countSQL := "SELECT COUNT(*),COUNT(CASE WHEN r.name_rank=? THEN 1 END)"
	var matchedLive []byte
	dest := []any{&page.Total, &page.ExactTitlePrefix}
	if len(liveRanks) > 0 {
		keys := make([]core.RatingKey, len(liveRanks))
		for i, row := range liveRanks {
			keys[i] = row.key
		}
		in, bound := c.keyMembership("r.key", false, keys)
		aggregate := "json_group_array(json_array(r.key,r.name_rank))"
		if store.DialectOf(c.db) == store.Postgres {
			aggregate = "CAST(json_agg(json_build_array(r.key,r.name_rank)) FILTER (WHERE " + in + ") AS TEXT)"
		} else {
			aggregate += " FILTER (WHERE " + in + ")"
		}
		countSQL += ",COALESCE(" + aggregate + ",'[]')"
		countArgs = append(countArgs, bound...)
		dest = append(dest, &matchedLive)
	}
	if err := db.QueryRowContext(ctx, admitted("0")+countSQL+match, countArgs...).Scan(dest...); err != nil {
		return page, err
	}
	if len(matchedLive) > 0 {
		var found [][2]int64
		if err := json.Unmarshal(matchedLive, &found); err != nil {
			return page, err
		}
		members := make(map[core.RatingKey]core.TitleNameRank, len(found))
		for _, row := range found {
			members[core.RatingKey(row[0])] = core.TitleNameRank(row[1])
		}
		for _, row := range liveRanks {
			if existing, ok := members[row.key]; !ok {
				page.Total++
				if row.nameRank == core.ExactTitleName {
					page.ExactTitlePrefix++
				}
			} else if row.nameRank == core.ExactTitleName && existing != core.ExactTitleName {
				page.ExactTitlePrefix++
			}
		}
	}
	if limit <= 0 || offset >= page.Total {
		return page, nil
	}
	sqlOffset, sqlLimit := max(0, offset), limit
	if len(liveRanks) > 0 {
		sqlOffset, sqlLimit = 0, limit+min(max(0, offset), math.MaxInt-limit)
	}
	viewer := int64(0)
	if core.SearchAffinity(ctx) != nil {
		viewer = core.CatalogViewerID(ctx)
	}
	affinitySQL, affinityArgs := searchPageAffinitySQL(viewer)
	score := `CASE WHEN native_score IS NULL THEN credited WHEN credit_score IS NULL THEN native
		WHEN native>credited THEN native ELSE credited END`
	pageSQL := admitted(affinitySQL) + `, scored AS (
			SELECT key,name_rank,popularity,native_score,credit_score,sort_num,sort_title,
			native_score+CASE affinity WHEN 2 THEN 0.06 WHEN 1 THEN 0.04 ELSE 0 END AS native,
			credit_score+CASE affinity WHEN 2 THEN 0.0006 WHEN 1 THEN 0.0003 ELSE 0 END AS credited
			FROM admitted
		)
		SELECT key,name_rank,popularity,sort_num,sort_title,` + score + ` AS score FROM scored
		ORDER BY name_rank DESC,` + searchPageOrderSQL(order, store.DialectOf(c.db)) + ` LIMIT ? OFFSET ?`
	args = append(args, affinityArgs...)
	args = append(args, policyArgs...)
	for _, source := range pluginRanks {
		args = append(args, source.Args...)
	}
	rows, err := store.QueryRead(ctx, db, pageSQL, append(args, sqlLimit, sqlOffset)...)
	if err != nil {
		return page, err
	}
	var stored []rootSearchRank
	for rows.Next() {
		var row rootSearchRank
		if err := rows.Scan(&row.key, &row.nameRank, &row.popularity, &row.sortNumber, &row.sortTitle, &row.score); err != nil {
			rows.Close()
			return page, err
		}
		stored = append(stored, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return page, err
	}

	ranked := stored
	if len(liveRanks) > 0 {
		for i := range liveRanks {
			liveRanks[i].liveSortValues(order)
		}
		ranked = append(ranked, liveRanks...)
		slices.SortStableFunc(ranked, func(a, b rootSearchRank) int { return compareSearchOrder(order, a, b) })
		seen := make(map[core.RatingKey]bool, len(ranked))
		ranked = slices.DeleteFunc(ranked, func(row rootSearchRank) bool {
			if seen[row.key] {
				return true
			}
			seen[row.key] = true
			return false
		})
		start := min(len(ranked), max(0, offset))
		ranked = ranked[start:min(len(ranked), start+min(limit, math.MaxInt-start))]
	}

	selected := make([]core.RatingKey, 0, len(ranked))
	for _, row := range ranked {
		if row.live == nil && !row.key.IsPluginKey() {
			selected = append(selected, row.key)
		}
	}
	byKey, err := c.cachedProjectedTitles(ctx, selected, c.visibleLocalTitle)
	if err != nil {
		return page, err
	}
	for _, row := range ranked {
		title, ok := byKey[row.key]
		if row.live != nil {
			title, ok = *row.live, true
		} else if row.key.IsPluginKey() {
			title, ok = core.Title{Key: row.key}, true
		}
		if ok {
			title.SearchScore = row.score
			page.Items = append(page.Items, title)
		}
	}
	return page, nil
}

type rootSearchRank struct {
	key        core.RatingKey
	nameRank   core.TitleNameRank
	popularity float64
	sortNumber float64
	sortTitle  string
	score      float64
	live       *core.Title
}

func compareRootSearchRank(a, b rootSearchRank) int {
	if value := cmp.Compare(b.nameRank, a.nameRank); value != 0 {
		return value
	}
	if value := cmp.Compare(b.score, a.score); value != 0 {
		return value
	}
	if value := cmp.Compare(b.popularity, a.popularity); value != 0 {
		return value
	}
	return cmp.Compare(a.key, b.key)
}

func (c *Catalog) rankLiveSearchRoots(ctx context.Context, query string, live []core.Title) ([]rootSearchRank, error) {
	keys, err := c.searchCanonicalKeys(ctx, query, live)
	if err != nil {
		return nil, err
	}
	ranks := make([]rootSearchRank, 0, len(live))
	match := TitleNameMatcher(query)
	for i := range live {
		ranks = append(ranks, rootSearchRank{key: keys[i], nameRank: match(live[i]), score: live[i].SearchScore,
			popularity: live[i].Popularity, live: &live[i]})
	}
	slices.SortStableFunc(ranks, compareRootSearchRank)
	seen := make(map[core.RatingKey]bool, len(ranks))
	return slices.DeleteFunc(ranks, func(row rootSearchRank) bool {
		if seen[row.key] {
			return true
		}
		seen[row.key] = true
		return false
	}), nil
}

// StoredRootSearchPage uses the key-only reader when this request can be
// answered by the stored title lexicon. The caller keeps the general search
// entry point for sources and query modes not represented by these keys.
func (c *Catalog) StoredRootSearchPage(ctx context.Context, query string, types []core.MediaType, filters []core.Filter, order core.SearchPageOrder, offset, limit, liveLimit int,
	pluginRanks []core.StoredPluginSearchRank, pluginLive []core.Title, authorizeLive func(context.Context, []core.Title) ([]core.Title, error)) (core.CanonicalSearchPage, bool, error) {
	if len(c.sourceSearches(slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow))) > 0 {
		return core.CanonicalSearchPage{}, false, nil
	}
	ix, rootDone := c.requestSearchIndex()
	if ix != nil {
		rootDone = nil
	}
	var childDone <-chan struct{}
	if slices.Contains(types, core.TypeSeason) || slices.Contains(types, core.TypeEpisode) {
		childDone = c.requestChildSearch()
		if c.searchIx.children.Load() != nil {
			childDone = nil
		}
	}
	if rootDone != nil || childDone != nil {
		timer := time.NewTimer(searchIndexFirstWait)
		defer timer.Stop()
		for rootDone != nil || childDone != nil {
			select {
			case <-rootDone:
				rootDone = nil
			case <-childDone:
				childDone = nil
			case <-timer.C:
				return core.CanonicalSearchPage{}, false, nil
			case <-ctx.Done():
				return core.CanonicalSearchPage{}, false, ctx.Err()
			}
		}
	}
	keys, ready := c.RankedSearchRootKeys(query, types)
	if !ready {
		return core.CanonicalSearchPage{}, false, nil
	}

	live := c.liveSearchRoots(ctx, query, types, liveLimit)
	var err error
	if len(live) > 0 && authorizeLive != nil {
		live, err = authorizeLive(ctx, live)
		if err != nil {
			return core.CanonicalSearchPage{}, true, err
		}
	}
	live = append(live, pluginLive...)
	page, err := c.readSearchRootPage(ctx, query, keys, live, filters, pluginRanks, order, offset, limit)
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

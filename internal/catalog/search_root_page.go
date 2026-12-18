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

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// searchRootAdmission compiles the ordinary catalogue predicates against a
// key-driven relation of search hits. A root can match any granted library.
func (c *Catalog) searchRootAdmission(ctx context.Context, filters []core.Filter, rankedKey string) (string, []any, error) {
	if len(filters) == 0 {
		return "1=0", nil, nil
	}
	cfg, now := c.config(), c.now().Unix()
	var alternatives []string
	var args []any
	for _, requested := range filters {
		f := c.viewerPaging(ctx, requested)
		f.SearchVisibility = true
		f.SearchRestricted = core.CatalogViewerRestricted(ctx)
		switch f.Type {
		case core.TypeEpisode, core.TypeSeason:
			condition, values, err := c.searchChildAdmission(f, rankedKey)
			if err != nil {
				return "", nil, err
			}
			alternatives = append(alternatives, condition)
			args = append(args, values...)
			continue
		}
		// Search credit-name conditions use the displayed credit. Browse's
		// person-wide name index can admit credits under other names.
		credits := f.Credits
		if len(credits) > 0 {
			f.Credits = nil
			f.Person = 0
		}
		where, values, err := c.browseWhereForCandidates(f, false, browseAllTiers, cfg, now, false, true)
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
		alternatives = append(alternatives, "("+strings.Join(conds, " AND ")+")")
		args = append(args, values...)
	}
	return "t.adult=0 AND " + searchWithoutAlias("t.key") + " AND (" + strings.Join(alternatives, " OR ") + ")", args, nil
}

// searchChildAdmission uses the same parent split, inherited visibility,
// source membership and child watch-state compiler as episode/season browse.
func (c *Catalog) searchChildAdmission(f core.Filter, rankedKey string) (string, []any, error) {
	if f.ChildVisibility == nil {
		policy := f
		f.ChildVisibility = &policy
	}
	alias := "e"
	var where string
	var args []any
	var err error
	if f.Type == core.TypeEpisode {
		where, args, err = c.storedEpisodesWhere(f)
	} else {
		alias = "s"
		where, args, err = c.storedSeasonsWhere(f, false)
	}
	if err != nil {
		return "", nil, err
	}
	return "EXISTS (SELECT 1 FROM catalog_titles " + alias + " WHERE " + alias + ".key=" + rankedKey +
		" AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=" + alias + ".show_key AND " + where + "))", args, nil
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
func (c *Catalog) readSearchRootPage(ctx context.Context, query string, keys []core.TitleSearchKey, live []core.Title, filters []core.Filter, pluginRanks []core.StoredPluginSearchRank, order core.SearchPageOrder, offset, limit int, leading core.SearchLeadingResults) (core.CanonicalSearchPage, error) {
	var page core.CanonicalSearchPage
	anchor := order.StartAt
	if order.AdjacentTo != 0 {
		anchor = order.AdjacentTo
	}
	if len(filters) == 0 && len(pluginRanks) == 0 && len(live) == 0 {
		if anchor != 0 {
			return page, core.ErrNotFound
		}
		return page, nil
	}
	where, policyArgs, err := c.searchRootAdmission(ctx, filters, "r.key")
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
	var credits string
	var creditArgs []any
	var creditYear int
	if len(filters) > 0 && !IsStoredTitleIDSearch(query) && !IsPersonIDSearch(query) {
		types := make([]core.MediaType, 0, len(filters))
		for _, filter := range filters {
			types = append(types, filter.Type)
		}
		credits, creditArgs, creditYear, err = c.searchCreditRanks(ctx, query, types)
		if err != nil {
			return page, err
		}
	}
	storedArms, _ := ctx.Value(storedLexemeSourceKey{}).([]storedPostingArm)
	countArms := consolidateSingleTermPostings(parseSearchQuery(query), storedArms)
	storedSource := renderStoredPostingRanks(countArms, "", nil, 0, true)
	var postingPolicy string
	var postingPolicyArgs []any
	if len(storedArms) > 0 {
		postingPolicy, postingPolicyArgs, err = c.searchRootAdmission(ctx, filters, "t.key")
		if err != nil {
			return page, err
		}
	}
	if !order.MatchEpisodeParents && leading == nil && storedSource.sql == "" && len(keys) == 0 && credits == "" && len(live) == 0 && len(pluginRanks) == 0 {
		if anchor != 0 {
			return page, core.ErrNotFound
		}
		return page, nil
	}
	var episodeParents storedLexemeRankSource
	if order.MatchEpisodeParents {
		episodeParents, err = c.episodeParentSearchRanks(ctx, query, filters)
		if err != nil {
			return page, err
		}
	}
	rankSQL := func(source storedLexemeRankSource) (string, []any) {
		if source.sql == "" {
			source = storedLexemeRankSource{sql: c.searchRootKeySourceSQL(), args: []any{string(raw)}}
		}
		prefix := "WITH native AS (" + source.sql + ")"
		bind := slices.Clone(source.args)
		union := "SELECT key,name_rank,score,CAST(NULL AS INTEGER) AS tier,CAST(NULL AS DOUBLE PRECISION) AS ceiling FROM native"
		if episodeParents.sql != "" {
			prefix += ", episode_parents AS (" + episodeParents.sql + ")"
			bind = append(bind, episodeParents.args...)
			union += " UNION ALL SELECT key,name_rank,score,NULL,NULL FROM episode_parents"
		}
		if credits != "" {
			prefix += ", " + credits
			union += " UNION ALL SELECT key,name_rank,score,tier,ceiling FROM credit_ranks"
			bind = append(bind, creditArgs...)
		}
		prefix += ", hits AS (" + union + "), ranks AS (SELECT key,MAX(name_rank) AS name_rank," +
			"MAX(CASE WHEN tier IS NULL THEN score END) AS native_score,MAX(CASE WHEN tier IS NOT NULL THEN score END) AS credit_score," +
			"MAX(ceiling) AS credit_ceiling FROM hits GROUP BY key) "
		return prefix, bind
	}
	prefix, args := rankSQL(storedSource)
	setPageRank := func(bounded bool) {
		if len(storedArms) == 0 {
			return
		}
		// The index orders default title relevance. Explicit sorts and an
		// arbitrary anchor need the admitted keys to compare stored sort
		// fields, but they do not invoke the lexical scorer on those keys.
		window := 0
		if bounded && order.Sort == "" && anchor == 0 {
			window = postingPagePrefix(offset, limit)
		}
		prefix, args = rankSQL(renderStoredPostingRanks(storedArms, postingPolicy, postingPolicyArgs, window, false))
	}
	nativeMatch := " FROM ranks r JOIN catalog_titles t ON t.key=r.key WHERE " + where
	now := c.now()
	admitted := func(sortNumber, sortSecondary, sortTitle, sortTitleSecondary, affinity string) string {
		union := "SELECT t.key,r.name_rank,r.native_score,r.credit_score,t.popularity," + sortNumber +
			" AS sort_num," + sortSecondary + " AS sort_secondary," + sortTitle + " AS sort_title," + sortTitleSecondary + " AS sort_title_secondary," + affinity + " AS affinity,r.credit_ceiling,t.year AS year,CAST(0 AS BIGINT) AS collection_library" + nativeMatch
		if len(pluginRanks) > 0 {
			var sources []string
			for _, source := range pluginRanks {
				title, identity, number, secondary := "''", "''", "0.0", "0"
				if source.TitleOrder {
					title, identity = "p.sort_title", "p.member_ref"
				}
				if source.SortFacts {
					title, identity, number, secondary = "p.search_sort_title", "p.search_sort_title_secondary", "p.search_sort_number", "p.search_sort_secondary"
				}
				if order.Sort == core.SortRandom {
					number = strings.ReplaceAll(sortNumber, "t.key", "p.key")
				}
				sources = append(sources, "SELECT p.key,p.name_rank,p.score,p.popularity,"+title+" AS sort_title,"+
					identity+" AS member_ref,"+number+" AS sort_num,"+secondary+" AS sort_secondary,CAST("+
					fmt.Sprint(source.CollectionLibrary)+" AS BIGINT) AS collection_library FROM ("+source.SQL+") p")
			}
			plugins := strings.Join(sources, " UNION ALL ")
			if len(sources) > 1 {
				// Multiple published views can admit the same backing plugin
				// item. Retain the first rank for its stable item key.
				plugins = "SELECT key,name_rank,score,popularity,sort_title,member_ref,sort_num,sort_secondary,collection_library FROM (SELECT matches.*," +
					"ROW_NUMBER() OVER (PARTITION BY key ORDER BY name_rank DESC,score DESC,popularity DESC,collection_library,sort_title,member_ref) AS pick FROM (" +
					plugins + ") matches) ranked WHERE pick=1"
			}
			union += " UNION ALL SELECT p.key,p.name_rank,p.score,NULL,p.popularity,p.sort_num,p.sort_secondary,p.sort_title,p.member_ref,0,NULL,0,p.collection_library FROM (" + plugins + ") p"
		}
		sql := prefix + ", admitted AS (" + union + ")"
		if creditYear == 0 {
			return sql + ", eligible AS (SELECT admitted.*,credit_score AS eligible_credit_score FROM admitted) "
		}
		// Like standalone people search, prefer the requested year only
		// when an eligible credit matches it. The window consumes the
		// admitted rows once, including for count-only requests.
		year := fmt.Sprint(creditYear)
		return sql + ", credit_year AS (SELECT admitted.*,MAX(CASE WHEN credit_score IS NOT NULL AND year=" + year +
			" THEN 1 ELSE 0 END) OVER () AS found FROM admitted), eligible AS (SELECT credit_year.*,CASE WHEN found=0 OR year=" + year +
			" THEN credit_score END AS eligible_credit_score FROM credit_year WHERE native_score IS NOT NULL OR found=0 OR year=" + year + ") "
	}
	match := " FROM eligible r"
	db := c.metadataReader(ctx)
	var pivot int64
	if order.Sort == core.SortRandom {
		identity := fmt.Sprintf("%d:%q:%q:%q", core.CatalogViewerID(ctx), core.SearchClientFrom(ctx), core.BrowseScope(ctx), strings.ToLower(query))
		pivot, order.Desc = searchShuffleOrder(order, identity)
	}
	liveRanks, err := c.rankLiveSearchRoots(ctx, query, live, order, now, pivot, 0)
	if err != nil {
		return page, err
	}
	if anchor != 0 && leading == nil {
		setPageRank(false)
		scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, args, policyArgs, pluginRanks)
		if err != nil {
			return page, err
		}
		return c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
	}

	var matchedLive []byte
	var frequency storedFrequencyCount
	if credits == "" && episodeParents.sql == "" && len(keys) == 0 && anchor == 0 {
		frequency, err = c.readStoredFrequencyTotal(ctx, countArms, liveRanks, filters, &page)
		if err != nil {
			return page, err
		}
	}
	if frequency.coverage == "" || len(frequency.extras) > 0 || len(pluginRanks) > 0 {
		if frequency.coverage != "" {
			// Count only contributions that lie outside the coverage
			// counted from its stored frequency.
			source := renderStoredPostingRanks(frequency.extras, "", nil, 0, true)
			if source.sql != "" {
				source.sql = "SELECT hits.* FROM (" + source.sql + ") AS hits WHERE NOT " + postingExists("?", "hits.key")
				source.args = append(source.args, frequency.coverage)
			}
			prefix, args = rankSQL(source)
		}
		countArgs := append(slices.Clone(args), policyArgs...)
		for _, source := range pluginRanks {
			countArgs = append(countArgs, source.Args...)
		}
		countArgs = append(countArgs, int(core.ExactTitleName))
		countSQL := "SELECT COUNT(*),COUNT(CASE WHEN r.name_rank=? THEN 1 END)," +
			"CASE WHEN COUNT(CASE WHEN r.name_rank>0 OR r.native_score>=0.83 OR r.eligible_credit_score>=0.83 THEN 1 END)>0 THEN 1 ELSE 0 END"
		var named int
		var count, exact int
		dest := []any{&count, &exact, &named}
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
		if err := db.QueryRowContext(ctx, admitted("0.0", "0", "''", "''", "0")+countSQL+match, countArgs...).Scan(dest...); err != nil {
			return page, err
		}
		page.Total += count
		page.ExactTitlePrefix += exact
		page.Named = page.Named || named != 0
	}
	members := frequency.live
	if members == nil {
		members = make(map[core.RatingKey]core.TitleNameRank)
	}
	if len(matchedLive) > 0 {
		var found [][2]int64
		if err := json.Unmarshal(matchedLive, &found); err != nil {
			return page, err
		}
		for _, row := range found {
			key := core.RatingKey(row[0])
			members[key] = max(members[key], core.TitleNameRank(row[1]))
		}
	}
	for _, row := range liveRanks {
		page.Named = page.Named || row.nameRank > 0 || row.score >= 0.83
		if existing, ok := members[row.key]; !ok {
			page.Total++
			if row.nameRank == core.ExactTitleName {
				page.ExactTitlePrefix++
			}
		} else if row.nameRank == core.ExactTitleName && existing != core.ExactTitleName {
			page.ExactTitlePrefix++
		}
	}
	if leading != nil {
		items, err := leading(ctx, page.Named, page.Total)
		if err != nil {
			return page, err
		}
		if len(items) > 0 {
			liveRanks, err := c.rankLiveSearchRoots(ctx, query, append(slices.Clone(items), live...), order, now, pivot, len(items))
			if err != nil {
				return page, err
			}
			setPageRank(false)
			scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, args, policyArgs, pluginRanks)
			if err != nil {
				return page, err
			}
			merged, err := c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
			merged.Named = page.Named
			return merged, err
		}
	}

	if anchor != 0 {
		setPageRank(false)
		scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, args, policyArgs, pluginRanks)
		if err != nil {
			return page, err
		}
		return c.readRankedSearchSlice(ctx, query, scoredSQL, bind, liveRanks, order, anchor, offset, limit)
	}
	if limit <= 0 || offset >= page.Total {
		return page, nil
	}
	sqlOffset, sqlLimit := max(0, offset), limit
	if len(liveRanks) > 0 {
		sqlOffset, sqlLimit = 0, limit+min(max(0, offset), math.MaxInt-limit)
	}
	setPageRank(true)
	scoredSQL, bind, err := c.storedSearchScored(ctx, order, now, pivot, admitted, args, policyArgs, pluginRanks)
	if err != nil {
		return page, err
	}
	pageSQL := scoredSQL + `SELECT * FROM stored_scored
		ORDER BY name_rank DESC,` + searchPageOrderSQL(order, store.DialectOf(c.db)) + ` LIMIT ? OFFSET ?`
	rows, err := store.QueryRead(ctx, db, pageSQL, append(bind, sqlLimit, sqlOffset)...)
	if err != nil {
		return page, err
	}
	var stored []rootSearchRank
	for rows.Next() {
		var row rootSearchRank
		if err := rows.Scan(&row.key, &row.nameRank, &row.popularity, &row.sortNumber, &row.sortSecondary, &row.sortTitle, &row.sortTitleSecondary, &row.collectionLibrary, &row.score); err != nil {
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

	return c.hydrateSearchRanks(ctx, query, page, ranked)
}

func (c *Catalog) storedSearchScored(ctx context.Context, order core.SearchPageOrder, now time.Time, pivot int64,
	admitted func(string, string, string, string, string) string, args, policyArgs []any, pluginRanks []core.StoredPluginSearchRank,
) (string, []any, error) {
	viewer := int64(0)
	if core.SearchAffinity(ctx) != nil {
		viewer = core.CatalogViewerID(ctx)
	}
	affinitySQL, affinityArgs := searchPageAffinitySQL(viewer)
	nativeAffinity := `CASE WHEN native_score<=0 THEN 0 ELSE CASE affinity WHEN 2 THEN 0.06 WHEN 1 THEN 0.04 ELSE 0 END END`
	if arms, _ := ctx.Value(storedLexemeSourceKey{}).([]storedPostingArm); len(arms) > 0 {
		// Impact ranks are the index order. Viewer affinity still applies
		// to credited and live results as those sources are merged.
		nativeAffinity = "0"
	}
	score := `CASE WHEN native_score IS NULL THEN credited WHEN eligible_credit_score IS NULL THEN native
		WHEN native>credited THEN native ELSE credited END`
	minimum := "MIN"
	if store.DialectOf(c.db) == store.Postgres {
		minimum = "LEAST"
	}
	sortNumber, sortSecondary, sortTitle, sortTitleSecondary, sortArgs, err := c.searchOrderProjection(order, now)
	if err != nil {
		return "", nil, err
	}
	if order.Sort == core.SortRandom {
		sortNumber = fmt.Sprintf("((%s)-%d+%d)%%%d", sortNumber, randomPivot(pivot, order.Desc), shuffleRange, shuffleRange)
	}
	scoredSQL := admitted(sortNumber, sortSecondary, sortTitle, sortTitleSecondary, affinitySQL) + `, scored AS (
			SELECT key,name_rank,popularity,native_score,eligible_credit_score,sort_num,sort_secondary,sort_title,sort_title_secondary,collection_library,
			native_score+` + nativeAffinity + ` AS native,
			CASE WHEN eligible_credit_score IS NOT NULL THEN ` + minimum + `(credit_ceiling,
				eligible_credit_score+CASE affinity WHEN 2 THEN 0.0006 WHEN 1 THEN 0.0003 ELSE 0 END) END AS credited
			FROM eligible
		), stored_scored AS (
			SELECT key,name_rank,popularity,sort_num,sort_secondary,sort_title,sort_title_secondary,collection_library,` + score + ` AS score FROM scored
		) `
	args = append(args, sortArgs...)
	args = append(args, affinityArgs...)
	args = append(args, policyArgs...)
	for _, source := range pluginRanks {
		args = append(args, source.Args...)
	}

	return scoredSQL, args, nil
}

func (c *Catalog) hydrateSearchRanks(ctx context.Context, query string, page core.CanonicalSearchPage, ranked []rootSearchRank) (core.CanonicalSearchPage, error) {
	selected := make([]core.RatingKey, 0, len(ranked))
	for _, row := range ranked {
		if row.live == nil && !row.key.IsPluginKey() {
			selected = append(selected, row.key)
		}
	}
	byKey, err := c.readAdmittedSearchTitles(ctx, selected)
	if err != nil {
		return page, err
	}
	var exact map[core.RatingKey]core.TitleNameRank
	if arms, _ := ctx.Value(storedLexemeSourceKey{}).([]storedPostingArm); len(arms) > 0 {
		exact, err = c.storedPageNameRanks(ctx, query, selected)
		if err != nil {
			return page, err
		}
	}
	for _, row := range ranked {
		title, ok := byKey[row.key]
		if row.live != nil {
			title, ok = *row.live, true
		} else if row.key.IsPluginKey() {
			title, ok = core.Title{Key: row.key, LibraryID: row.collectionLibrary}, true
		}
		if ok {
			if row.nameRank == ExactTitleName || exact[row.key] == ExactTitleName {
				title.SearchExactName = strings.Join(core.FoldSearchWords(query), " ")
			}
			title.SearchScore = row.score
			page.Items = append(page.Items, title)
		}
	}
	return page, nil
}

// These keys already passed the SQL admission policy. Use the projection
// requested by the client without applying discovery listability again.
func (c *Catalog) readAdmittedSearchTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	candidates := core.SearchCandidatesFrom(ctx)
	list := core.SearchListFacts(ctx) && candidates != nil
	card := core.SearchCardFacts(ctx)
	summary := core.SearchSummaryFacts(ctx)
	if !list && !card && !summary {
		return c.cachedProjectedTitles(ctx, keys, func(*core.Title) bool { return true })
	}
	byKey := make(map[core.RatingKey]core.Title, len(keys))
	if len(keys) == 0 {
		return byKey, nil
	}
	facts := c.viewerPolicyFacts(ctx) | c.policyFacts(c.visibilityFor(ctx))
	if candidates != nil {
		facts |= candidates.Facts
	}
	if card {
		facts |= core.FactGenres | core.FactKeywords | core.FactStudios
	}
	args := make([]any, len(keys))
	for i, key := range keys {
		args[i] = int64(key)
	}
	items, err := c.readVisibilityRowFacts(ctx, args, facts, true, true)
	if err != nil {
		return nil, err
	}
	if err := c.ProjectEpisodeTitles(ctx, items); err != nil {
		return nil, err
	}
	if list {
		// Plex enriches these rows after selecting its per-hub output.
		candidates.MarkPartial(keys)
	}
	for _, title := range items {
		byKey[title.Key] = title
	}
	return byKey, nil
}

type rootSearchRank struct {
	key                core.RatingKey
	collectionLibrary  core.LibraryID
	nameRank           core.TitleNameRank
	popularity         float64
	sortNumber         float64
	sortSecondary      int
	sortTitle          string
	sortTitleSecondary string
	score              float64
	leadPosition       int
	live               *core.Title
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

func (c *Catalog) rankLiveSearchRoots(ctx context.Context, query string, live []core.Title, order core.SearchPageOrder, now time.Time, pivot int64, leadingCount int) ([]rootSearchRank, error) {
	keys, err := c.searchCanonicalKeys(ctx, live)
	if err != nil {
		return nil, err
	}
	ranks := make([]rootSearchRank, 0, len(live))
	match := TitleNameMatcher(query)
	for i := range live {
		rank := rootSearchRank{key: keys[i], nameRank: match(live[i]), score: live[i].SearchScore,
			popularity: live[i].Popularity, live: &live[i]}
		if i < leadingCount {
			rank.leadPosition = i + 1
		}
		rank.liveSortValues(order, now)
		if order.Sort == core.SortRandom {
			rank.sortNumber = float64((int64(rank.sortNumber) - randomPivot(pivot, order.Desc) + shuffleRange) % shuffleRange)
		}
		ranks = append(ranks, rank)
	}
	slices.SortStableFunc(ranks, func(a, b rootSearchRank) int { return compareSearchOrder(order, a, b) })
	seen := make(map[core.RatingKey]bool, len(ranks))
	return slices.DeleteFunc(ranks, func(row rootSearchRank) bool {
		if seen[row.key] {
			return true
		}
		seen[row.key] = true
		return false
	}), nil
}

// StoredRootSearchPage merges ranked catalogue keys with admitted plugin
// sources before reading display metadata for a single page.
func (c *Catalog) StoredRootSearchPage(ctx context.Context, query string, types []core.MediaType, filters []core.Filter, order core.SearchPageOrder, offset, limit int,
	pluginRanks []core.StoredPluginSearchRank, pluginLive []core.Title, leading core.SearchLeadingResults, authorizeLive func(context.Context, []core.Title) ([]core.Title, error)) (core.CanonicalSearchPage, bool, error) {
	var live []core.Title
	if len(filters) > 0 {
		if IsStoredTitleIDSearch(query) || IsPersonIDSearch(query) {
			hits, err := c.searchByTitleID(ctx, parseSearchTitleID(query),
				slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow))
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			for i := range hits {
				hits[i].SearchScore = 1
			}
			live = c.FilterVisibility(ctx, hits)
		} else {
			if err := c.markStoredLexiconPending(ctx); err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			joined, tail, handled, err := c.searchJoinedRanks(ctx, query, types, filters, authorizeLive)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			if handled {
				page, err := c.readSearchRootPage(ctx, query, joined, append(tail, pluginLive...), filters, pluginRanks, order, offset, limit, nil)
				return page, true, err
			}
			rankSource, err := c.storedPostingArms(ctx, parseSearchQuery(query), types, core.ScopedSearch(ctx), false)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
			ctx = context.WithValue(ctx, storedLexemeSourceKey{}, rankSource)
			live, err = c.liveSearchRoots(ctx, query, types)
			if err != nil {
				return core.CanonicalSearchPage{}, true, err
			}
		}
	}
	var err error
	if len(live) > 0 && authorizeLive != nil {
		live, err = authorizeLive(ctx, live)
		if err != nil {
			return core.CanonicalSearchPage{}, true, err
		}
	}
	live = append(live, pluginLive...)
	personID := IsPersonIDSearch(query)
	if personID {
		limit = min(limit, max(0, PersonSearchLimit-offset))
	}
	page, err := c.readSearchRootPage(ctx, query, nil, live, filters, pluginRanks, order, offset, limit, leading)
	if personID {
		page.Total = min(page.Total, PersonSearchLimit)
		page.ExactTitlePrefix = min(page.ExactTitlePrefix, page.Total)
	}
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

package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// storedLexemeAnchors includes a literal joined-name route and a spelling
// route. For the spelling route a shared gram with a mandatory term is
// sufficient to read the lexeme. The ordinary ranker still decides matches.
func storedLexemeAnchors(query searchQuery, scoped bool) (roots, children []any) {
	rootSet, childSet := make(map[string]bool), make(map[string]bool)
	first := func(set map[string]bool, value string) {
		runes := []rune(value)
		if len(runes) != 0 {
			set[string(runes[:min(3, len(runes))])] = true
		}
	}
	queryPart := func(q searchQuery) {
		first(rootSet, q.join)
		first(rootSet, q.noArticle)
		var word string
		for _, part := range q.words {
			if !isSearchFiller(part) && len([]rune(part)) > len([]rune(word)) {
				word = part
			}
		}
		if word == "" && len(q.words) > 0 {
			word = q.words[0]
		}
		runes := []rune(word)
		edits := q.spell(word)
		switch {
		case edits == 0:
			first(rootSet, word)
		default:
			if len(runes) == 4 {
				// One edit leaves one of the halves intact, except a
				// transposition across their boundary.
				rootSet[string(runes[:2])] = true
				rootSet[string(runes[2:])] = true
				rootSet[string([]rune{runes[0], runes[2], runes[1]})] = true
			} else {
				width := 2
				if len(runes) >= 10 {
					width = 3
				}
				for i := 0; i+width <= len(runes); i++ {
					rootSet[string(runes[i:i+width])] = true
				}
				if len(runes) == 3 {
					for _, r := range runes {
						rootSet[string(r)] = true
					}
				}
			}
		}

		if scoped && len(q.words) == 1 && slices.ContainsFunc(q.runes, isUnspacedSearchRune) {
			first(rootSet, q.join)
		}
	}
	queryPart(query)
	if query.yearless != nil {
		queryPart(*query.yearless)
	}
	if relaxed := query.relax(); relaxed != nil {
		// The relaxed name matcher may drop the last word.
		if len(relaxed.words) > 1 {
			shorter := newSearchQuery(relaxed.words[:len(relaxed.words)-1])
			shorter.correctShort = true
			queryPart(shorter)
		}
	}
	first(childSet, query.join)
	for _, anchor := range childSearchAnchors(query.words) {
		first(childSet, anchor)
	}
	values := func(set map[string]bool) []any {
		ordered := make([]string, 0, len(set))
		for gram := range set {
			ordered = append(ordered, gram)
		}
		slices.Sort(ordered)
		out := make([]any, 0, len(ordered))
		for _, gram := range ordered {
			out = append(out, gram)
		}
		return out
	}
	return values(rootSet), values(childSet)
}

func storedLexemeSource(sq searchQuery, types []core.MediaType, scoped bool) (string, []any) {
	if len(sq.words) == 0 {
		return "", nil
	}
	movie := slices.Contains(types, core.TypeMovie)
	show := slices.Contains(types, core.TypeShow)
	season := slices.Contains(types, core.TypeSeason)
	episode := slices.Contains(types, core.TypeEpisode)
	if !movie && !show && !season && !episode {
		return "", nil
	}
	roots, children := storedLexemeAnchors(sq, scoped)
	var args []any
	var arms []string
	probe := func(grams []any, kinds string) {
		if len(grams) == 0 {
			return
		}
		arms = append(arms, `SELECT t.key FROM catalog_search_lexeme_grams g
			JOIN catalog_search_lexemes n ON n.id=g.lexeme AND n.field<>5
			JOIN catalog_titles t ON t.key=n.key WHERE g.gram IN (`+placeholders(len(grams))+`) AND t.type IN (`+kinds+`)`)
		args = append(args, grams...)
	}
	if movie || show {
		kinds := "'movie','show'"
		if movie && !show {
			kinds = "'movie'"
		} else if show && !movie {
			kinds = "'show'"
		}
		probe(roots, kinds)
		if movie {
			arms = append(arms, `SELECT t.key FROM catalog_search_lexeme_grams g
				JOIN catalog_search_lexemes n ON n.id=g.lexeme AND n.field=5
				JOIN catalog_titles t ON t.collection_id=n.key AND t.type='movie'
				WHERE g.gram IN (`+placeholders(len(roots))+`)`)
			args = append(args, roots...)
		}
	}
	if season || episode {
		kinds := "'season','episode'"
		if season && !episode {
			kinds = "'season'"
		} else if episode && !season {
			kinds = "'episode'"
		}
		probe(children, kinds)
	}
	return strings.Join(arms, " UNION "), args
}

func (c *Catalog) storedLexicalKeys(ctx context.Context, query string, types []core.MediaType) ([]core.TitleSearchKey, map[core.RatingKey]string, error) {
	sq := parseSearchQuery(query)
	movie, show := slices.Contains(types, core.TypeMovie), slices.Contains(types, core.TypeShow)
	source, args := storedLexemeSource(sq, types, core.ScopedSearch(ctx))
	if source == "" {
		return nil, nil, nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), `WITH found AS MATERIALIZED (`+source+`)
		SELECT t.key,t.type,t.year,t.popularity,t.vote_count,n.field,n.name,
			COALESCE(NULLIF(t.collection_name,''),f.name,'') AS franchise
		FROM found JOIN catalog_titles t ON t.key=found.key
		JOIN catalog_search_lexemes n ON n.key=t.key AND n.field<4
		LEFT JOIN catalog_franchises f ON f.collection_id=t.collection_id AND f.member_count>=2
		WHERE t.adult=0 AND `+searchWithoutAlias("t.key")+" ORDER BY t.key,n.field,n.id", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var records []*searchRecord
	childrenIndex := &childSearchLexicon{grams: make(map[string][]uint32)}
	for rows.Next() {
		var key core.RatingKey
		var kind core.MediaType
		var pop float64
		var year, votes, field int
		var name, franchise string
		if err := rows.Scan(&key, &kind, &year, &pop, &votes, &field, &name, &franchise); err != nil {
			return nil, nil, err
		}
		if kind == core.TypeMovie || kind == core.TypeShow {
			if len(records) == 0 || records[len(records)-1].key != int64(key) {
				record := &searchRecord{key: int64(key), pop: pop, votes: votes, year: year, franchise: franchiseSearchName(franchise)}
				if kind == core.TypeShow {
					record.kind = titleKindShow
				}
				records = append(records, record)
			}
			record := records[len(records)-1]
			if len(record.names) < searchMaxNames {
				record.names = appendSearchName(record.names, name)
			}
			continue
		}
		if n := len(childrenIndex.titles); n == 0 || childrenIndex.titles[n-1].key != key {
			childrenIndex.titles = append(childrenIndex.titles, childSearchTitle{key: key, kind: kind, year: year, votes: votes, popularity: pop})
		}
		child := &childrenIndex.titles[len(childrenIndex.titles)-1]
		switch field {
		case 0:
			child.title = name
		case 1:
			child.original = name
		case 2:
			child.english = name
		case 3:
			child.aliases = append(child.aliases, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	// Each request builds only the matching word postings, without a
	// process-wide catalogue build or any display-title hydration.
	ix := buildTitleIndex(records)
	sq.literalSequels = true
	if sq.yearless != nil {
		sq.yearless.literalSequels = true
	}
	hits := rankAllTitleHits(sq, func(q searchQuery) []indexHit {
		return ix.titleHits(q, movie, show, nil)
	})
	out := make([]core.TitleSearchKey, 0, len(hits))
	scores := make(map[core.RatingKey]float64, len(hits))
	exact := make(map[core.RatingKey]string)
	match := TitleNameMatcher(query)
	namedRoot := false
	for _, hit := range hits {
		key := core.RatingKey(ix.keys[hit.title])
		nameRank := match(core.Title{SearchExactName: hit.exactName})
		for i := ix.nameAt[hit.title]; i < ix.nameAt[hit.title+1] && nameRank < ExactTitleName; i++ {
			nameRank = max(nameRank, match(core.Title{Title: ix.name(i), Year: int(ix.years[hit.title])}))
		}
		out = append(out, core.TitleSearchKey{Key: key, Score: hit.score, NameRank: nameRank})
		scores[key] = hit.score
		if hit.exactName != "" {
			exact[key] = hit.exactName
		}
		namedRoot = namedRoot || nameRank != UnmatchedTitleName
	}
	if core.ScopedSearch(ctx) {
		for _, key := range ix.appendSubstringKeys(sq, movie, show, nil, scores, func(uint32) bool { return true }, 0) {
			out = append(out, core.TitleSearchKey{Key: key, Score: scores[key]})
		}
	}
	if len(childrenIndex.titles) > 0 {
		// The durable index already selected the child names. Build only
		// their temporary exact substring map for the shared ranker.
		childrenIndex.indexNames(0)
		if len([]rune(query)) < 3 {
			head := make([]core.RatingKey, 0, len(childrenIndex.titles))
			for _, title := range childrenIndex.titles {
				head = append(head, title.key)
			}
			out = append(out, childrenIndex.search(query, types, namedRoot, head, true)...)
		} else {
			out = append(out, childrenIndex.search(query, types, namedRoot, nil, false)...)
		}
	}
	return out, exact, nil
}

func (c *Catalog) markStoredLexiconPending(ctx context.Context) error {
	var pending int
	err := c.metadataReader(ctx).QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending)
	if pending != 0 {
		core.SearchPendingFrom(ctx).Mark()
	}
	return err
}

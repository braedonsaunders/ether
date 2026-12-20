package catalog

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type storedPostingArm struct {
	gram       string
	gramEnd    string
	gramStrict bool
	kinds      string
	tier       int
	nameRank   core.TitleNameRank
	where      string
	args       []any
	franchise  bool
	coverage   bool
}

func (arm storedPostingArm) gramWhere(alias string) (string, []any) {
	col := alias + ".gram"
	if arm.gramEnd == "" {
		return col + "=?", []any{arm.gram}
	}
	op := ">="
	if arm.gramStrict {
		op = ">"
	}
	return col + op + "? AND " + col + "<?", []any{arm.gram, arm.gramEnd}
}

// nextSearchPrefix returns the exclusive bytewise UTF-8 / COLLATE "C" upper
// bound for strings beginning with prefix.
func nextSearchPrefix(prefix string) string {
	runes := []rune(prefix)
	for len(runes) > 0 {
		r := runes[len(runes)-1]
		switch {
		case r < 0xD7FF, r >= 0xE000 && r < unicode.MaxRune:
			runes[len(runes)-1] = r + 1
			return string(runes)
		case r == 0xD7FF:
			runes[len(runes)-1] = 0xE000
			return string(runes)
		default:
			runes = runes[:len(runes)-1]
		}
	}
	return ""
}

type storedSearchTerm struct {
	literal          string
	driver           string
	grams            []string
	words            []string
	unspaced         bool
	lexiconPrefix    bool
	hasLiteral       bool
	gramLo           string
	gramHi           string
	exactDocs        int64
	suffixDocs       int64
	suffixWords      int64
	singleSuffixGram string
	total            int64
}

// storedSearchTerms chooses a posting source for each mandatory term. Short
// 1..3 rune terms read stored edge prefixes (w:), 4+ rune terms resolve
// through the vocabulary B-tree (v:), and scoped CJK queries retain their
// short substring postings (u:).
func storedSearchTerms(query searchQuery, scoped bool) []storedSearchTerm {
	seen := make(map[string]bool)
	var terms []storedSearchTerm
	for _, word := range query.words {
		if seen[word] || (len(query.words) > 1 && isSearchFiller(word)) {
			continue
		}
		seen[word] = true
		term := storedSearchTerm{literal: word}
		runes := []rune(word)
		switch {
		case len(query.words) == 1 && scoped && slices.ContainsFunc(runes, isUnspacedSearchRune):
			term.unspaced = true
			if len(runes) <= 2 {
				term.grams = []string{"u:" + word}
			} else {
				for i := 0; i+2 <= len(runes); i++ {
					gram := "u:" + string(runes[i:i+2])
					if !slices.Contains(term.grams, gram) {
						term.grams = append(term.grams, gram)
					}
				}
			}
		case len(runes) <= storedShortPrefixRunes:
			term.grams = []string{"w:" + word}
		default:
			term.lexiconPrefix = true
			term.gramLo = "v:" + word
			term.gramHi = "v:" + nextSearchPrefix(word)
		}
		terms = append(terms, term)
	}
	if len(terms) == 0 && len(query.words) != 0 {
		return storedSearchTerms(newSearchQuery(query.words[:1]), scoped)
	}
	return terms
}

func (c *Catalog) storedPostingFrequencies(ctx context.Context, grams []string) (map[string]int64, error) {
	counts := make(map[string]int64, len(grams))
	if len(grams) == 0 {
		return counts, nil
	}
	args := make([]any, len(grams))
	for i, gram := range grams {
		args[i] = gram
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx),
		"SELECT gram,documents FROM catalog_search_frequency WHERE gram IN ("+placeholders(len(args))+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var gram string
		var documents int64
		if err := rows.Scan(&gram, &documents); err != nil {
			return nil, err
		}
		counts[gram] = documents
	}
	return counts, rows.Err()
}

func (c *Catalog) resolveLexiconTermFrequencies(ctx context.Context, terms []storedSearchTerm) error {
	var branches []string
	var args []any
	for i := range terms {
		if !terms[i].lexiconPrefix {
			continue
		}
		branches = append(branches, "SELECT CAST(? AS INTEGER) AS idx,"+
			"COALESCE((SELECT documents FROM catalog_search_frequency WHERE gram=?),0) AS exact_docs,"+
			"COALESCE(SUM(documents),0) AS suffix_docs,"+
			"COUNT(*) AS suffix_words,"+
			"COALESCE(MIN(gram),'') AS single_gram "+
			"FROM catalog_search_frequency WHERE gram>? AND gram<? AND documents>0")
		args = append(args, i, terms[i].gramLo, terms[i].gramLo, terms[i].gramHi)
	}
	if len(branches) == 0 {
		return nil
	}
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), strings.Join(branches, " UNION ALL "), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		var exactDocs, suffixDocs, suffixWords int64
		var singleGram string
		if err := rows.Scan(&idx, &exactDocs, &suffixDocs, &suffixWords, &singleGram); err != nil {
			return err
		}
		terms[idx].exactDocs = exactDocs
		terms[idx].suffixDocs = suffixDocs
		terms[idx].suffixWords = suffixWords
		if suffixWords == 1 {
			terms[idx].singleSuffixGram = singleGram
		}
	}
	return rows.Err()
}

type storedSpelling struct {
	word      string
	documents int64
}

func (c *Catalog) storedSpellingMatches(ctx context.Context, word string, edits int) ([]storedSpelling, error) {
	if edits == 0 || len([]rune(word)) > 24 {
		return nil, nil
	}
	signatures := spellingSignatures(word, edits)
	args := make([]any, 0, len(signatures)+4)
	for _, signature := range signatures {
		args = append(args, signature)
	}
	// Distance is checked against the small signature-selected word
	// vocabulary. Neither the count nor the page repeats the edit work.
	query := `WITH words AS MATERIALIZED (
		SELECT DISTINCT word FROM catalog_search_spellings WHERE signature IN (` + placeholders(len(signatures)) + `)
	), near AS MATERIALIZED (
		SELECT w.word,f.documents,ether_rank_distance(?,w.word,?) AS edits
		FROM words w JOIN catalog_search_frequency f ON f.gram='v:'||w.word
		WHERE w.word<>?
	)
	SELECT word,documents FROM near WHERE edits<=? ORDER BY edits,documents DESC,word LIMIT ?`
	args = append(args, word, edits, word, edits, searchNearPerWord)
	rows, err := store.QueryRead(ctx, c.metadataReader(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var matches []storedSpelling
	for rows.Next() {
		var match storedSpelling
		if err := rows.Scan(&match.word, &match.documents); err != nil {
			return nil, err
		}
		matches = append(matches, match)
	}
	return matches, rows.Err()
}

func postingExists(gram string, key string) string {
	return "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key + " AND x.gram=" + gram + " LIMIT 1 OFFSET 0)"
}

func (c *Catalog) storedTermMatch(term storedSearchTerm, key string) (string, []any) {
	var literal string
	var args []any
	if term.hasLiteral {
		switch {
		case !term.lexiconPrefix:
			literal = postingExists("?", key)
			args = []any{term.grams[0]}
		case term.suffixDocs == 0 && term.exactDocs > 0:
			literal = postingExists("?", key)
			args = []any{term.gramLo}
		case term.exactDocs == 0 && term.suffixWords == 1:
			literal = postingExists("?", key)
			args = []any{term.singleSuffixGram}
		default:
			literal = "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key + " AND x.gram>=? AND x.gram<? LIMIT 1 OFFSET 0)"
			args = []any{term.gramLo, term.gramHi}
		}
	}
	if len(term.words) == 0 {
		return literal, args
	}
	correctionArgs := make([]any, 0, len(term.words))
	for _, word := range term.words {
		correctionArgs = append(correctionArgs, "v:"+word)
	}
	correction := "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key +
		" AND x.gram IN (" + placeholders(len(term.words)) + ") LIMIT 1 OFFSET 0)"
	if !term.hasLiteral {
		return correction, correctionArgs
	}
	return "(" + literal + " OR " + correction + ")", append(args, correctionArgs...)
}

func (c *Catalog) storedTermArms(ctx context.Context, query searchQuery, kinds string, scoped bool) ([]storedPostingArm, bool, error) {
	terms := storedSearchTerms(query, scoped)
	if len(terms) == 0 {
		return nil, false, nil
	}
	var exactGrams []string
	for _, term := range terms {
		if !term.lexiconPrefix {
			exactGrams = append(exactGrams, term.grams...)
		}
	}
	frequency, err := c.storedPostingFrequencies(ctx, exactGrams)
	if err != nil {
		return nil, false, err
	}
	if err := c.resolveLexiconTermFrequencies(ctx, terms); err != nil {
		return nil, false, err
	}
	missingPrefix := false
	for i := range terms {
		term := &terms[i]
		var prefixDocs int64
		switch {
		case term.lexiconPrefix:
			prefixDocs = term.exactDocs + term.suffixDocs
			term.total = prefixDocs
		case term.unspaced:
			term.driver = term.grams[0]
			for _, gram := range term.grams[1:] {
				if frequency[gram] < frequency[term.driver] {
					term.driver = gram
				}
			}
			term.total = frequency[term.driver]
			prefixDocs = term.total
		default:
			term.driver = term.grams[0]
			prefixDocs = frequency[term.driver]
			term.total = prefixDocs
		}
		term.hasLiteral = prefixDocs > 0
		// A miss on a mandatory term goes through the spelling
		// vocabulary. In particular a relaxed three-letter retry never
		// turns into an all-title search for three single-rune grams.
		if prefixDocs == 0 {
			missingPrefix = true
			words, err := c.storedSpellingMatches(ctx, term.literal, query.spell(term.literal))
			if err != nil {
				return nil, false, err
			}
			for _, word := range words {
				term.words = append(term.words, word.word)
				term.total += word.documents
			}
		}
	}
	rarest := 0
	for i := 1; i < len(terms); i++ {
		if terms[i].total < terms[rarest].total {
			rarest = i
		}
	}
	if terms[rarest].total == 0 {
		return nil, missingPrefix, nil
	}
	driver := terms[rarest]
	var remaining []string
	var remainingArgs []any
	for i, term := range terms {
		if i != rarest {
			predicate, bind := c.storedTermMatch(term, "p.key")
			remaining = append(remaining, predicate)
			remainingArgs = append(remainingArgs, bind...)
		}
	}
	infix := "instr"
	if store.DialectOf(c.db) == store.Postgres {
		infix = "strpos"
	}
	if len(terms) > 1 {
		var probes []string
		for _, term := range terms {
			probe := infix + "(' '||n.words,?)>0"
			remainingArgs = append(remainingArgs, " "+term.literal)
			for _, word := range term.words {
				probe += " OR " + infix + "(' '||n.words||' ',?)>0"
				remainingArgs = append(remainingArgs, " "+word+" ")
			}
			probes = append(probes, "("+probe+")")
		}
		remaining = append(remaining, "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND "+
			strings.Join(probes, " AND ")+" LIMIT 1 OFFSET 0)")
	}
	base := strings.Join(remaining, " AND ")
	arm := func(gram string, tier int, where string, args []any) storedPostingArm {
		if base != "" && where != "" {
			where = base + " AND " + where
		} else if base != "" {
			where = base
		}
		return storedPostingArm{gram: gram, kinds: kinds, tier: tier, where: where,
			args: append(slices.Clone(remainingArgs), args...)}
	}
	var result []storedPostingArm
	switch {
	case driver.unspaced:
		if frequency[driver.driver] > 0 {
			where, bind := "", []any(nil)
			if len([]rune(driver.literal)) > 2 {
				where = "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND " +
					infix + "(replace(n.words,' ',''),?)>0 LIMIT 1 OFFSET 0)"
				bind = []any{driver.literal}
			}
			result = append(result, arm(driver.driver, postingInfix, where, bind))
		}
	case driver.lexiconPrefix:
		if driver.exactDocs > 0 {
			result = append(result, arm(driver.gramLo, postingWordStart, "", nil))
		}
		if driver.suffixDocs > 0 {
			if driver.suffixWords == 1 {
				result = append(result, arm(driver.singleSuffixGram, postingWordStart, "", nil))
			} else {
				rangeArm := arm(driver.gramLo, postingWordStart, "", nil)
				rangeArm.gramEnd = driver.gramHi
				rangeArm.gramStrict = true
				result = append(result, rangeArm)
			}
		}
	default:
		if frequency[driver.driver] > 0 {
			result = append(result, arm(driver.driver, postingWordStart, "", nil))
		}
	}
	for _, word := range driver.words {
		result = append(result, arm("v:"+word, postingCorrection, "", nil))
	}
	return result, missingPrefix, nil
}

func (c *Catalog) storedPostingArms(ctx context.Context, query searchQuery, types []core.MediaType, scoped, exactOnly bool) ([]storedPostingArm, error) {
	var kinds []string
	for _, kind := range []core.MediaType{core.TypeMovie, core.TypeShow, core.TypeSeason, core.TypeEpisode} {
		if slices.Contains(types, kind) {
			kinds = append(kinds, "'"+string(kind)+"'")
		}
	}
	if len(kinds) == 0 || query.join == "" {
		return nil, nil
	}
	kindSQL := strings.Join(kinds, ",")
	var arms []storedPostingArm
	add := func(gram string, tier int, nameRank core.TitleNameRank, where string, args ...any) {
		arms = append(arms, storedPostingArm{gram: gram, kinds: kindSQL, tier: tier, nameRank: nameRank, where: where, args: args})
	}
	addPrefix := func(prefix string, strictJoined, strictArticle bool, tier int, nameRank core.TitleNameRank, where string, args ...any) {
		if len([]rune(prefix)) <= storedShortPrefixRunes {
			add("h:"+prefix, tier, nameRank, where, args...)
			return
		}
		end := nextSearchPrefix(prefix)
		arms = append(arms,
			storedPostingArm{
				gram: "n:" + prefix, gramEnd: "n:" + end, gramStrict: strictJoined,
				kinds: kindSQL, tier: tier, nameRank: nameRank, where: where, args: slices.Clone(args),
			},
			storedPostingArm{
				gram: "a:" + prefix, gramEnd: "a:" + end, gramStrict: strictArticle,
				kinds: kindSQL, tier: tier, nameRank: nameRank, where: where, args: slices.Clone(args),
			},
		)
	}
	var exactWhere string
	var exactArgs []any
	whole := len(query.words) == 1 || len(query.words[len(query.words)-1]) >= 3
	if !whole {
		exactWhere = "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND n.words=? LIMIT 1 OFFSET 0)"
		exactArgs = append(exactArgs, strings.Join(query.words, " "))
	}
	add("n:"+query.join, postingExact, ExactTitleName, exactWhere, exactArgs...)
	if exactOnly {
		return arms, nil
	}
	if whole {
		add("a:"+query.join, postingNear, NearTitleName, "")
		if query.noArticle != "" {
			add("n:"+query.noArticle, postingNear, NearTitleName, "")
		}
	}
	addPrefix(query.join, whole, whole, postingNameStart, UnmatchedTitleName, "")
	if query.noArticle != "" {
		addPrefix(query.noArticle, whole, false, postingNameStart, UnmatchedTitleName, "")
	}
	if query.yearless != nil {
		add("n:"+query.yearless.join, postingNear, NearTitleName, "p.year=?", query.year)
		add("n:"+query.yearless.join, postingWordStart, UnmatchedTitleName, "p.year<>?", query.year)
		addPrefix(query.yearless.join, true, false, postingWordStart, UnmatchedTitleName, "p.year=?", query.year)
	}
	terms, missingPrefix, err := c.storedTermArms(ctx, query, kindSQL, scoped)
	if err != nil {
		return nil, err
	}
	arms = append(arms, terms...)
	if relaxed := query.relax(); relaxed != nil && (len(terms) == 0 || missingPrefix) {
		hasMatch := len(terms) > 0
		if hasMatch {
			// A vocabulary hit only identifies a possible spelling. Check
			// for an actual intersection before it can suppress the retry.
			source := renderStoredPostingRanks(terms, "", nil, 1, false)
			err = c.metadataReader(ctx).QueryRowContext(ctx,
				"SELECT EXISTS (SELECT 1 FROM ("+source.sql+") AS strict_terms)", source.args...).Scan(&hasMatch)
			if err != nil {
				return nil, err
			}
		}
		if !hasMatch {
			relaxedArms, _, err := c.storedTermArms(ctx, *relaxed, kindSQL, scoped)
			if err != nil {
				return nil, err
			}
			for i := range relaxedArms {
				relaxedArms[i].tier = postingCorrection
			}
			arms = append(arms, relaxedArms...)
		}
	}
	if slices.Contains(types, core.TypeMovie) && len([]rune(query.join)) >= 3 {
		// Franchise names share the lexeme writer and impact ladder, but
		// their indexed posting addresses a collection of related movies.
		arms = append(arms, storedPostingArm{gram: "f:n:" + query.join, kinds: "'movie'", tier: postingNear, franchise: true})
		if len([]rune(query.join)) <= storedShortPrefixRunes {
			arms = append(arms, storedPostingArm{gram: "f:h:" + query.join, kinds: "'movie'", tier: postingNameStart, franchise: true})
		} else {
			arms = append(arms, storedPostingArm{
				gram: "f:n:" + query.join, gramEnd: "f:n:" + nextSearchPrefix(query.join), gramStrict: true,
				kinds: "'movie'", tier: postingNameStart, franchise: true,
			})
		}
	}
	return arms, nil
}

// Merge exact, article, title-prefix and word-prefix hits into their one
// stored coverage range for counting. Optional sources contribute only where
// that coverage does not already hold the title.
func consolidateSingleTermPostings(query searchQuery, arms []storedPostingArm) []storedPostingArm {
	if len(query.words) != 1 || len(arms) == 0 {
		return arms
	}
	var kinds string
	for _, arm := range arms {
		if arm.coverage {
			return arms
		}
		if kinds == "" {
			kinds = arm.kinds
		}
	}
	coverageGram := "v:" + query.join
	short := len(query.runes) <= storedShortPrefixRunes
	if short {
		coverageGram = "w:" + query.join
	}
	extra := make([]storedPostingArm, 0, len(arms))
	for _, arm := range arms {
		switch {
		case arm.franchise, strings.HasPrefix(arm.gram, "u:"), arm.tier == postingCorrection:
			extra = append(extra, arm)
		case !short && arm.tier == postingWordStart && arm.gram != coverageGram:
			// Strict vocabulary extensions (for example v:alphabet for "alpha").
			extra = append(extra, arm)
		case !short && arm.gramEnd != "" && (strings.HasPrefix(arm.gram, "n:") || strings.HasPrefix(arm.gram, "a:")):
			// Multi-word joined prefixes not already covered by v:<word>.
			if arm.where != "" {
				arm.where += " AND NOT " + postingExists("?", "p.key")
			} else {
				arm.where = "NOT " + postingExists("?", "p.key")
			}
			arm.args = append(slices.Clone(arm.args), coverageGram)
			extra = append(extra, arm)
		}
	}
	return append(extra, storedPostingArm{gram: coverageGram, kinds: kinds, coverage: true})
}

const liveSearchImpactSQL = "ether_search_impact(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count)"

func storedPostingRank(arm storedPostingArm) (string, string) {
	base := [...]string{"1.0", "0.96", "0.84", "0.72", "0.57", "0.50"}
	tier := min(arm.tier, len(base)-1)
	return fmt.Sprint(arm.nameRank), base[tier] + "+" + liveSearchImpactSQL
}

// Each arm has at most one posting per title (or is deduplicated by key).
// Postings are ordered by coarse quantized band DESC; when taking a top-K
// prefix, exact-gram arms stop at the K-th admitted candidate's boundary band
// and compute exact live scores from catalog_titles across that boundary band.
func renderStoredPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count bool) storedLexemeRankSource {
	var chunks []string
	var args []any
	for _, arm := range arms {
		name, score := storedPostingRank(arm)
		if arm.coverage {
			name = "CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END"
			score = "(CASE p.tier WHEN 0 THEN 1.0 WHEN 1 THEN 0.96 WHEN 2 THEN 0.84 WHEN 3 THEN 0.72 ELSE 0.57 END)+" + liveSearchImpactSQL
		}
		if count {
			// Only these confidence classes are used by the count.
			score = "0.5"
			switch {
			case arm.coverage:
				score = "CASE WHEN p.tier<=2 THEN 1.0 ELSE 0.5 END"
			case arm.tier <= postingNameStart:
				score = "1.0"
			}
		}
		join, key, kind := " JOIN catalog_titles t ON t.key=p.key", "t.key", "p.kind"
		if count {
			join, key = "", "p.key"
		}
		if arm.franchise {
			if count {
				// Franchise postings address collections. The covering
				// membership table expands them without another title join.
				join = " JOIN catalog_search_franchise_members member ON member.collection_id=p.key"
				key, kind = "member.key", "'movie'"
			} else {
				join = " JOIN catalog_franchises f ON f.collection_id=p.key AND f.member_count>=2 JOIN catalog_titles t ON t.collection_id=p.key"
				kind = "t.type"
			}
		}
		gramPred, gramBind := arm.gramWhere("p")
		tailWhere := []string{kind + " IN (" + arm.kinds + ")"}
		var tailArgs []any
		if !count && visible == "" {
			tailWhere = append(tailWhere, "t.adult=0", searchWithoutAlias("t.key"))
		}
		if arm.where != "" {
			tailWhere = append(tailWhere, arm.where)
			tailArgs = append(tailArgs, arm.args...)
		}
		if visible != "" {
			tailWhere = append(tailWhere, visible)
			tailArgs = append(tailArgs, visibleArgs...)
		}
		tailSQL := strings.Join(tailWhere, " AND ")

		whereSQL := gramPred + " AND " + tailSQL
		args = append(args, gramBind...)
		if !count && prefix > 0 && arm.gramEnd == "" && !arm.franchise {
			cutoffSQL := "COALESCE((SELECT p.band FROM catalog_search_postings p" + join +
				" WHERE " + gramPred + " AND " + tailSQL +
				" ORDER BY p.band DESC LIMIT 1 OFFSET ?),0)"
			whereSQL = gramPred + " AND p.band>=" + cutoffSQL + " AND " + tailSQL
			args = append(args, gramBind...)
			args = append(args, tailArgs...)
			args = append(args, max(0, prefix-1))
		}
		args = append(args, tailArgs...)

		selectSQL := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score FROM catalog_search_postings p" +
			join + " WHERE " + whereSQL
		if !count && prefix > 0 {
			// A range can match several names for the same title (or
			// franchise). Spend the prefix on distinct admitted keys, so
			// the later merge cannot shrink an otherwise full page.
			if arm.gramEnd != "" {
				selectSQL += " GROUP BY 1,2,3,t.popularity"
			}
			selectSQL += " ORDER BY score DESC,t.popularity DESC,t.key LIMIT ?"
			args = append(args, prefix)
		}
		chunks = append(chunks, "SELECT * FROM ("+selectSQL+") AS posting_range")
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

func (source storedLexemeRankSource) groupTitles() storedLexemeRankSource {
	if source.sql != "" {
		source.sql = "SELECT key,MAX(name_rank) AS name_rank,MAX(score) AS score FROM (" + source.sql + ") AS term_hits GROUP BY key"
	}
	return source
}

func postingPagePrefix(offset, limit int) int {
	if limit <= 0 {
		return 0
	}
	return limit + min(max(0, offset), math.MaxInt-limit-1) + 1
}

func (c *Catalog) markStoredLexiconPending(ctx context.Context) error {
	var pending int
	err := c.metadataReader(ctx).QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending)
	if pending != 0 {
		core.SearchPendingFrom(ctx).Mark()
	}
	return err
}

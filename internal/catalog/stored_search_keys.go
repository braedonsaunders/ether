package catalog

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type storedPostingArm struct {
	gram      string
	kinds     string
	tier      int
	nameRank  core.TitleNameRank
	where     string
	args      []any
	franchise bool
	coverage  bool
}

type storedSearchTerm struct {
	literal string
	driver  string
	grams   []string
	words   []string
	total   int64
}

// storedSearchTerms chooses a posting source for each mandatory term. A
// standalone term can match an infix once it reaches four runes.
// Multi-term searches and shorter terms require word boundaries. Scoped
// CJK queries retain their short substring postings.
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
		case len(query.words) == 1 && len(runes) >= 4:
			for i := 0; i+3 <= len(runes); i++ {
				gram := "g:" + string(runes[i:i+3])
				if !slices.Contains(term.grams, gram) {
					term.grams = append(term.grams, gram)
				}
			}
		case len(query.words) == 1 && len(runes) <= 2 && scoped && slices.ContainsFunc(runes, isUnspacedSearchRune):
			term.grams = []string{"u:" + word}
		default:
			term.grams = []string{"w:" + word}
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
	return "EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key + " AND x.gram=" + gram + ")"
}

func (c *Catalog) storedTermMatch(term storedSearchTerm, key string) (string, []any) {
	literal := postingExists("?", key)
	args := []any{term.grams[0]}
	if strings.HasPrefix(term.grams[0], "g:") {
		infix := "instr"
		if store.DialectOf(c.db) == store.Postgres {
			infix = "strpos"
		}
		// Drive the candidates from the rarest trigram, and verify the
		// contiguous literal on the candidate's stored folded names.
		literal = "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=" + key +
			" AND n.field<4 AND " + infix + "(replace(n.words,' ',''),?)>0)"
		args = []any{term.literal}
	}
	if len(term.words) == 0 {
		return literal, args
	}
	for _, word := range term.words {
		args = append(args, "v:"+word)
	}
	return "(" + literal + " OR EXISTS (SELECT 1 FROM catalog_search_postings x WHERE x.key=" + key +
		" AND x.gram IN (" + placeholders(len(term.words)) + ")))", args
}

func (c *Catalog) storedTermArms(ctx context.Context, query searchQuery, kinds string, scoped bool) ([]storedPostingArm, bool, error) {
	terms := storedSearchTerms(query, scoped)
	if len(terms) == 0 {
		return nil, false, nil
	}
	var all []string
	for _, term := range terms {
		all = append(all, term.grams...)
		all = append(all, "w:"+term.literal)
	}
	frequency, err := c.storedPostingFrequencies(ctx, all)
	if err != nil {
		return nil, false, err
	}
	missingPrefix := false
	for i := range terms {
		term := &terms[i]
		term.driver = term.grams[0]
		for _, gram := range term.grams[1:] {
			if frequency[gram] < frequency[term.driver] {
				term.driver = gram
			}
		}
		term.total = frequency[term.driver]
		// A miss on a mandatory term goes through the spelling
		// vocabulary. In particular a relaxed three-letter retry never
		// turns into an all-title search for three single-rune grams.
		if frequency["w:"+term.literal] == 0 {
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
	if len(terms) > 1 {
		infix := "instr"
		if store.DialectOf(c.db) == store.Postgres {
			infix = "strpos"
		}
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
			strings.Join(probes, " AND ")+")")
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
	if frequency[driver.driver] > 0 {
		if strings.HasPrefix(driver.driver, "w:") {
			result = append(result, arm(driver.driver, postingWordStart, "", nil))
		} else {
			literal := driver
			literal.words = nil
			match, args := c.storedTermMatch(literal, "p.key")
			result = append(result, arm("w:"+driver.literal, postingWordStart, "", nil))
			result = append(result, arm(driver.driver, postingInfix, match, args))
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
	var exactWhere string
	var exactArgs []any
	whole := len(query.words) == 1 || len(query.words[len(query.words)-1]) >= 3
	if !whole {
		exactWhere = "EXISTS (SELECT 1 FROM catalog_search_lexemes n WHERE n.key=p.key AND n.field<4 AND n.words=?)"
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
	add("h:"+query.join, postingNameStart, UnmatchedTitleName, "")
	if query.noArticle != "" {
		add("h:"+query.noArticle, postingNameStart, UnmatchedTitleName, "")
	}
	if query.yearless != nil {
		add("n:"+query.yearless.join, postingNear, NearTitleName, "p.year=?", query.year)
		add("n:"+query.yearless.join, postingWordStart, UnmatchedTitleName, "p.year<>?", query.year)
		add("h:"+query.yearless.join, postingWordStart, UnmatchedTitleName, "p.year=?", query.year)
	}
	terms, missingPrefix, err := c.storedTermArms(ctx, query, kindSQL, scoped)
	if err != nil {
		return nil, err
	}
	arms = append(arms, terms...)
	if len(query.words) == 1 && len(query.runes) < storedInfixRunes {
		arms = consolidateSingleTermPostings(query, arms)
	}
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
		arms = append(arms,
			storedPostingArm{gram: "f:n:" + query.join, kinds: "'movie'", tier: postingNear, franchise: true},
			storedPostingArm{gram: "f:h:" + query.join, kinds: "'movie'", tier: postingNameStart, franchise: true})
	}
	return arms, nil
}

// Merge exact, article, title-prefix and word-prefix hits into their one
// stored range. The infix and other sources contribute only where that
// coverage does not already hold the title.
func consolidateSingleTermPostings(query searchQuery, arms []storedPostingArm) []storedPostingArm {
	if len(query.words) != 1 || len(arms) == 0 {
		return arms
	}
	kinds := arms[0].kinds
	extra := make([]storedPostingArm, 0, len(arms))
	for _, arm := range arms {
		switch {
		case strings.HasPrefix(arm.gram, "g:"):
			arm.where += " AND NOT " + postingExists("?", "p.key")
			arm.args = append(slices.Clone(arm.args), "s:"+query.join)
			extra = append(extra, arm)
		case arm.franchise, strings.HasPrefix(arm.gram, "u:"), strings.HasPrefix(arm.gram, "v:"):
			extra = append(extra, arm)
		}
	}
	return append(extra, storedPostingArm{gram: "s:" + query.join, kinds: kinds, coverage: true})
}

func storedPostingRank(arm storedPostingArm) (string, string) {
	base := [...]string{"1.0", "0.96", "0.84", "0.72", "0.57", "0.50"}
	tier := min(arm.tier, len(base)-1)
	offset := "+p.impact"
	if arm.franchise {
		offset = "+ether_search_impact(CAST(t.popularity AS DOUBLE PRECISION),t.vote_count)"
	}
	return fmt.Sprint(arm.nameRank), base[tier] + offset
}

// Each arm has at most one posting per title. Taking the requested prefix
// from every ordered range still includes the global prefix after merging
// the ranges and picking one rank per title.
func renderStoredPostingRanks(arms []storedPostingArm, visible string, visibleArgs []any, prefix int, count bool) storedLexemeRankSource {
	var chunks []string
	var args []any
	var wordStart *storedPostingArm
	if count {
		for i := range arms {
			if strings.HasPrefix(arms[i].gram, "w:") && arms[i].tier == postingWordStart {
				wordStart = &arms[i]
				break
			}
		}
	}
	for i, arm := range arms {
		name, score := storedPostingRank(arm)
		var rankArgs []any
		if arm.coverage {
			name = "CASE p.tier WHEN 0 THEN 2 WHEN 1 THEN 1 ELSE 0 END"
			score = "(CASE p.tier WHEN 0 THEN 1.0 WHEN 1 THEN 0.96 WHEN 2 THEN 0.84 WHEN 3 THEN 0.72 ELSE 0.57 END)+p.impact"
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
		// A word-start arm already emits these titles. Attach any exact
		// or prefix evidence to that row with covering-index probes.
		if wordStart == &arms[i] {
			name, score, rankArgs = postingCountEvidence(arms)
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
		where := []string{"p.gram=?", kind + " IN (" + arm.kinds + ")"}
		if !count {
			where = append(where, "t.adult=0", searchWithoutAlias("t.key"))
		}
		args = append(args, rankArgs...)
		args = append(args, arm.gram)
		if arm.where != "" {
			where = append(where, arm.where)
			args = append(args, arm.args...)
		}
		if wordStart != nil && directNamePosting(arm) {
			covered, bind := countPostingProbe(*wordStart)
			where = append(where, "NOT "+covered)
			args = append(args, bind...)
		}
		if visible != "" {
			where = append(where, visible)
			args = append(args, visibleArgs...)
		}
		selectSQL := "SELECT " + key + " AS key," + name + " AS name_rank," + score + " AS score FROM catalog_search_postings p" +
			join + " WHERE " + strings.Join(where, " AND ")
		if !count && prefix > 0 {
			orderBy := "p.tier,p.impact DESC,p.popularity DESC,p.key"
			if arm.franchise {
				orderBy = "score DESC,t.popularity DESC,t.key"
			}
			selectSQL += " ORDER BY " + orderBy + " LIMIT ?"
			args = append(args, prefix)
		}
		chunks = append(chunks, "SELECT * FROM ("+selectSQL+") AS posting_range")
	}
	if len(chunks) == 0 {
		return storedLexemeRankSource{}
	}
	return storedLexemeRankSource{sql: strings.Join(chunks, " UNION ALL "), args: args}
}

func directNamePosting(arm storedPostingArm) bool {
	return !arm.franchise && arm.tier <= postingNameStart
}

// Conditions built for p.key still point to the current document. The
// year-specific arms compare the correlated posting's stored year.
func countPostingProbe(arm storedPostingArm) (string, []any) {
	where := "candidate.key=p.key AND candidate.gram=? AND candidate.kind IN (" + arm.kinds + ")"
	if arm.where != "" {
		where += " AND (" + arm.where + ")"
	}
	return "EXISTS(SELECT 1 FROM catalog_search_postings candidate WHERE " + where + ")", append([]any{arm.gram}, arm.args...)
}

func postingCountEvidence(arms []storedPostingArm) (string, string, []any) {
	var names, prefixes []string
	var nameArgs, prefixArgs []any
	for _, arm := range arms {
		if !directNamePosting(arm) {
			continue
		}
		probe, args := countPostingProbe(arm)
		if arm.nameRank > 0 {
			names = append(names, "WHEN "+probe+" THEN "+fmt.Sprint(arm.nameRank))
			nameArgs = append(nameArgs, args...)
		} else {
			prefixes = append(prefixes, probe)
			prefixArgs = append(prefixArgs, args...)
		}
	}
	name, score := "0", "0.5"
	if len(names) > 0 {
		name = "CASE " + strings.Join(names, " ") + " ELSE 0 END"
	}
	if len(prefixes) > 0 {
		score = "CASE WHEN " + strings.Join(prefixes, " OR ") + " THEN 1.0 ELSE 0.5 END"
	}
	return name, score, append(nameArgs, prefixArgs...)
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

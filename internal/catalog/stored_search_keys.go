package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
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

func (c *Catalog) markStoredLexiconPending(ctx context.Context) error {
	var pending int
	err := c.metadataReader(ctx).QueryRowContext(ctx, "SELECT pending FROM catalog_search_lexicon_progress WHERE id=1").Scan(&pending)
	if pending != 0 {
		core.SearchPendingFrom(ctx).Mark()
	}
	return err
}

package catalog

import (
	"cmp"
	"database/sql/driver"

	"modernc.org/sqlite"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ether_search_name_rank", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		query, _ := args[0].(string)
		title, _ := args[1].(string)
		year, _ := args[2].(int64)
		return int64(TitleNameMatcher(query)(core.Title{Title: title, Year: int(year)})), nil
	})
}

// RankedSearchRootKeys ranks only the published title lexicon. The caller
// can still choose the ordinary search path when there is no snapshot or
// the query requires ID, joined-title or trailing-year resolution.
func (c *Catalog) RankedSearchRootKeys(query string, types []core.MediaType) ([]core.TitleSearchKey, bool) {
	if id := parseSearchTitleID(query); id.valid() || id.rejectedLink {
		return nil, false
	}
	if _, year := searchTitleYear(query); year != 0 || joinedTitleSeparator.MatchString(query) {
		return nil, false
	}
	wantMovie := slices.Contains(types, core.TypeMovie)
	wantShow := slices.Contains(types, core.TypeShow)
	wantChildren := slices.Contains(types, core.TypeSeason) || slices.Contains(types, core.TypeEpisode)
	query = strings.TrimSpace(query)
	st := &c.searchIx
	st.freshMu.RLock()
	ix := st.ix.Load()
	childNames := st.children.Load()
	if ix == nil || wantChildren && childNames == nil {
		st.freshMu.RUnlock()
		return nil, false
	}
	hits := st.rankedLexiconHits(ix, parseSearchQuery(query), wantMovie, wantShow, 0, true)
	st.freshMu.RUnlock()
	match := TitleNameMatcher(query)
	keys := make([]core.TitleSearchKey, 0, len(hits))
	seen := make(map[core.RatingKey]bool, len(hits))
	for _, h := range hits {
		key := core.RatingKey(h.ix.keys[h.title])
		if seen[key] {
			continue
		}
		seen[key] = true
		nameRank := match(core.Title{SearchExactName: h.exactName})
		for i := h.ix.nameAt[h.title]; i < h.ix.nameAt[h.title+1] && nameRank < ExactTitleName; i++ {
			nameRank = max(nameRank, match(core.Title{Title: h.ix.name(i), Year: int(h.ix.years[h.title])}))
		}
		keys = append(keys, core.TitleSearchKey{Key: key, Score: h.score, NameRank: nameRank})
	}
	if wantChildren {
		namedRoot := slices.ContainsFunc(keys, func(row core.TitleSearchKey) bool { return row.NameRank != UnmatchedTitleName })
		head, bounded := ix.childShort.candidates(query, slices.Contains(types, core.TypeSeason), slices.Contains(types, core.TypeEpisode))
		keys = append(keys, childNames.search(query, types, namedRoot, head, bounded)...)
	}
	// The lexicon already orders scores by popularity and key. Keep that
	// order within each title-name tier.
	slices.SortStableFunc(keys, func(a, b core.TitleSearchKey) int {
		return cmp.Compare(b.NameRank, a.NameRank)
	})
	return keys, true
}

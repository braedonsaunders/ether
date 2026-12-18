package catalog

import (
	"cmp"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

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
	if !wantMovie && !wantShow {
		return nil, true
	}

	st := &c.searchIx
	st.freshMu.RLock()
	defer st.freshMu.RUnlock()
	ix := st.ix.Load()
	if ix == nil {
		return nil, false
	}
	hits := st.rankedLexiconHits(ix, parseSearchQuery(query), wantMovie, wantShow, 0, true)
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
	// The lexicon already orders scores by popularity and key. Keep that
	// order within each title-name tier.
	slices.SortStableFunc(keys, func(a, b core.TitleSearchKey) int {
		return cmp.Compare(b.NameRank, a.NameRank)
	})
	return keys, true
}

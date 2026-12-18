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
func (c *Catalog) RankedSearchRootKeys(query string, types []core.MediaType, scoped bool) ([]core.TitleSearchKey, bool) {
	if id := parseSearchTitleID(query); id.valid() || id.rejectedLink {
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
	defer st.freshMu.RUnlock()
	sq := parseSearchQuery(query)
	hits := st.rankedLexiconHits(ix, sq, wantMovie, wantShow, 0, true)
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
	if scoped && len(sq.words) == 1 && slices.ContainsFunc(sq.runes, isUnspacedSearchRune) {
		// Only the scoped read should get a substring-only hit. Existing
		// title and alias scores retain precedence, while membership and
		// visibility for every key still run in the shared page/count SQL.
		scores := make(map[core.RatingKey]float64, len(keys))
		for _, hit := range keys {
			scores[hit.Key] = hit.Score
		}
		added := ix.appendSubstringKeys(sq, wantMovie, wantShow, nil, scores, func(t uint32) bool {
			return st.latest[ix.keys[t]] == 0
		}, 0)
		for _, segment := range st.fresh {
			added = segment.ix.appendSubstringKeys(sq, wantMovie, wantShow, added, scores, func(t uint32) bool {
				return st.latest[segment.ix.keys[t]] == segment.version[t]
			}, 0)
		}
		for _, key := range added {
			keys = append(keys, core.TitleSearchKey{Key: key, Score: scores[key]})
		}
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

package collections

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// facetFilter is the catalogue condition of a local facet collection
// (localFacetSpec): titles of its type with its genre or studio. It is the
// collection's own rule's filter, which is exact for these fields.
func facetFilter(d store.Dialect, facet string) (string, []any) {
	typ, rest, _ := strings.Cut(facet, "|")
	field, value, _ := strings.Cut(rest, "|")
	r := &rule{field: field, op: "in"}
	if field == "genre" {
		r.class, r.tags = classTags, []string{value}
	} else {
		r.class, r.refs = classRefs, []ref{{Name: value}}
	}
	f := catalogueRuleFilter(d, r, nil)
	return "t.type=? AND (" + f.where + ")", append([]any{typ}, f.args...)
}

// facetMembers reads a local facet collection's members, most popular
// first as the catalogue orders them. The read follows the facet's titles,
// not the catalogue.
func (s *Service) facetMembers(ctx context.Context, facet string) ([]core.RatingKey, error) {
	// One page asks for the same list for its rows, their cards and their proofs.
	return reqmemo.Do(ctx, fmt.Sprintf("collections:facet:%p:%s", s, facet), func() ([]core.RatingKey, error) {
		where, args := facetFilter(store.DialectOf(s.db), facet)
		return s.mirror.KeysWhere(ctx, where, args, true)
	})
}

// firstFacetMembers reads at least the first n of facetMembers. whole says that these are
// all of them.
func (s *Service) firstFacetMembers(ctx context.Context, facet string, n int) (keys []core.RatingKey, whole bool, err error) {
	typ, rest, _ := strings.Cut(facet, "|")
	if field, value, _ := strings.Cut(rest, "|"); field == "genre" {
		pred, args := store.FoldShadowInSQL(store.DialectOf(s.db), "f.genre", "f.genre_fold", []string{value})
		first, err := reqmemo.Do(ctx, fmt.Sprintf("collections:facet-first:%p:%s:%d", s, facet, n), func() ([]core.RatingKey, error) {
			keys, _, err := s.mirror.MostPopularOfGenre(ctx, typ, pred, args, n)
			return keys, err
		})
		if len(first) == n || err != nil {
			return first, false, err
		}
	}
	keys, err = s.facetMembers(ctx, facet)
	return keys, true, err
}

// facetCount is the number of a local facet collection's members.
func (s *Service) facetCount(ctx context.Context, facet string) (int, error) {
	where, args := facetFilter(store.DialectOf(s.db), facet)
	return s.mirror.CountWhere(ctx, where, args)
}

// facetHas reports whether key is a member of a local facet collection.
func (s *Service) facetHas(ctx context.Context, facet string, key core.RatingKey) (bool, error) {
	where, args := facetFilter(store.DialectOf(s.db), facet)
	keys, err := s.mirror.KeysWhere(ctx, "t.key=? AND "+where, append([]any{int64(key)}, args...), false)
	return len(keys) > 0, err
}

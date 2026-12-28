package collections

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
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
	first, err := reqmemo.Do(ctx, s.firstFacetKey(facet, n), func() (catalog.FacetFirst, error) {
		found, err := s.readFirstOfFacets(ctx, []string{facet}, n)
		return found[facet], err
	})
	if first.Known || err != nil {
		return first.Keys, first.Whole, err
	}
	keys, err = s.facetMembers(ctx, facet)
	return keys, true, err
}

func (s *Service) firstFacetKey(facet string, n int) string {
	return fmt.Sprintf("collections:facet-first:%p:%s:%d", s, facet, n)
}

func (s *Service) facetAsk(facet string) (ask catalog.FacetAsk) {
	typ, rest, _ := strings.Cut(facet, "|")
	field, value, _ := strings.Cut(rest, "|")
	ask.Type = typ
	if field == "genre" {
		ask.Table = "catalog_genres"
		ask.Where, ask.Args = store.FoldShadowInSQL(store.DialectOf(s.db), "f.genre", "f.genre_fold", []string{value})
		return ask
	}
	ask.Table, ask.Where, ask.Args = "catalog_studios", "LOWER(f.studio) IN (?)", []any{value}
	return ask
}

func (s *Service) readFirstOfFacets(ctx context.Context, facets []string, n int) (map[string]catalog.FacetFirst, error) {
	asks := make([]catalog.FacetAsk, len(facets))
	for i, facet := range facets {
		asks[i] = s.facetAsk(facet)
	}
	found, err := s.mirror.MostPopularOfFacets(ctx, asks, n)
	if err != nil {
		return nil, err
	}
	out := make(map[string]catalog.FacetFirst, len(facets))
	for i, facet := range facets {
		out[facet] = found[i]
	}
	return out, nil
}

// noteFirstMembers reads the beginnings of several collections at once, for openBeginning
// with the same n in the same request. A page has dozens of them, and one question each is
// what takes the time.
func (s *Service) noteFirstMembers(ctx context.Context, rows []*specRow, n int) error {
	if !reqmemo.Active(ctx) {
		return nil
	}
	var facets []string
	for _, row := range rows {
		facet, ok := localFacetSpec(row.spec)
		if !ok || slices.Contains(facets, facet) {
			continue
		}
		if _, read := reqmemo.Lookup[catalog.FacetFirst](ctx, s.firstFacetKey(facet, n)); !read {
			facets = append(facets, facet)
		}
	}
	if len(facets) < 2 {
		return nil
	}
	found, err := s.readFirstOfFacets(ctx, facets, n)
	if err != nil {
		return err
	}
	for _, facet := range facets {
		_, _ = reqmemo.Do(ctx, s.firstFacetKey(facet, n), func() (catalog.FacetFirst, error) { return found[facet], nil })
	}
	return nil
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

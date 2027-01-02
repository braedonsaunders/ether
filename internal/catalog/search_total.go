package catalog

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The total of a search is exact: every title that matches and that the viewer
// may see. The file and the memory say what matches; what the viewer may see
// the database says, by the rules of the page.

// matchCount is the titles of a query that the viewer may see.
type matchCount struct {
	hits     []titleHit // in key order
	admitted titleSet
	m        *titleMatches
}

// name returns how well key's name answers the query, if it is counted.
func (n *matchCount) name(key core.RatingKey) (core.TitleNameRank, bool) {
	ord, ok := n.m.snapshot.Find(int64(key))
	if !ok || !n.admitted.has(ord) {
		return 0, false
	}
	at, ok := slices.BinarySearchFunc(n.hits, ord, func(hit titleHit, ord uint32) int { return int(hit.ord) - int(ord) })
	if !ok {
		return 0, false
	}
	return n.hits[at].nameRank(), true
}

// countMatches counts the titles found by name, those given beside them and those
// of the people found into page, each once.
func (c *Catalog) countMatches(ctx context.Context, m *titleMatches, given []core.TitleSearchKey, credits *creditMatches, viewer *admission, wait time.Duration, page *core.CanonicalSearchPage) (*matchCount, error) {
	n := &matchCount{m: m}
	var err error
	if n.hits, err = m.all(ctx); err != nil {
		return nil, err
	}
	var more []titleHit
	for _, row := range given {
		if ord, ok := m.snapshot.Find(int64(row.Key)); ok {
			more = append(more, titleHit{ord: ord, name: uint8(row.NameRank), named: true})
		}
	}
	slices.SortFunc(more, func(a, b titleHit) int { return int(a.ord) - int(b.ord) })
	n.hits = mergeHits(n.hits, more)
	if credits != nil {
		more = more[:0:0]
		for _, credit := range credits.hits {
			more = append(more, titleHit{ord: credit.ord, named: credit.tier >= personTierNearExact})
		}
		n.hits = mergeHits(n.hits, more)
	}
	if len(n.hits) == 0 {
		n.admitted = newTitleSet(m.snapshot.Len())
		return n, nil
	}
	if n.admitted, err = viewer.seen(ctx, n.hits, wait); err != nil {
		return nil, err
	}
	for _, hit := range n.hits {
		if !n.admitted.has(hit.ord) {
			continue
		}
		page.Total++
		page.Named = page.Named || hit.named
		if hit.nameRank() == ExactTitleName {
			page.ExactTitlePrefix++
		}
	}
	return n, nil
}

// searchExceptions is U: the films and shows, of the types in filters, for
// which a dated title of the catalogue isn't simply in scope. Every other
// dated title passes one of the filters. ok is false where that can't be told.
//
// It rests on the browse total's own rule (tallyShape, tallyUnsettled). A
// search differs from a browse in that a title needn't be in the mirror, and
// that an undated one can be in scope; those are all in U. An adult title is
// in no list.
func (c *Catalog) searchExceptions(ctx context.Context, filters []core.Filter) (types []core.MediaType, keys string, args []any, ok bool) {
	if core.CatalogViewerRestricted(ctx) {
		return nil, "", nil, false
	}
	release, _ := c.searchRootReleaseSQL("t")
	if c.orPlaybackPin(ctx, "t", release) != release {
		return nil, "", nil, false
	}
	var arms []string
	plain := map[core.MediaType]bool{}
	for _, f := range filters {
		if f.Type != core.TypeMovie && f.Type != core.TypeShow {
			return nil, "", nil, false
		}
		if !slices.Contains(types, f.Type) {
			types = append(types, f.Type)
		}
		if plain[f.Type] {
			// Filters of one type add to each other.
			continue
		}
		if f.Type == core.TypeMovie && c.config().ReleaseMode == config.ModeDigital {
			continue
		}
		f = c.viewerPaging(ctx, f)
		if !f.CatalogCandidates {
			if policy := c.libraryViewerPolicy(ctx, f, f.CatalogViewerID, true); policy != nil {
				if hidden, _ := policy.ForDialect(store.DialectOf(c.db)).SQLHidden(); hidden != "0=1" {
					continue
				}
			}
			f.CatalogCandidates = true
		}
		shape, whole := c.tallyShape(f)
		if !whole || shape.genre != "" || shape.country != "" || shape.studioNames != "" || shape.years || shape.yearSet != nil ||
			shape.first != nil || shape.ranked {
			continue
		}
		// The titles in memory know nothing of the tally's own bookkeeping.
		shape.pending, shape.staged, shape.unaired = false, false, false
		unsettled, unsettledArgs := c.tallyUnsettled(shape, f)
		arms, args = append(arms, unsettled), append(args, unsettledArgs...)
		plain[f.Type] = true
	}
	for _, typ := range types {
		if !plain[typ] {
			return nil, "", nil, false
		}
		arms, args = append(arms, "SELECT key FROM catalog_titles WHERE type=? AND released_ts=0"), append(args, string(typ))
	}
	// The number that a title had before two were found to be one.
	arms = append(arms, "SELECT old_key FROM catalog_identity_alias")
	return types, strings.Join(arms, " UNION ALL "), args, len(types) > 0
}

// countPluginItems counts the items of plugins that a search shows beside films
// and shows. sql names the eligible rows ("WITH ... eligible AS").
func (c *Catalog) countPluginItems(ctx context.Context, sql string, args []any, page *core.CanonicalSearchPage) error {
	statement := sql + "SELECT COUNT(*),COUNT(CASE WHEN r.name_rank=? THEN 1 END)," +
		"CASE WHEN COUNT(CASE WHEN r.name_rank>0 OR r.native_score>=0.83 THEN 1 END)>0 THEN 1 ELSE 0 END FROM eligible r"
	db := c.metadataReader(ctx)
	var items, exact, named int
	if err := store.ScanReadWithoutJIT(ctx, db, store.PlanOnce(db, statement), append(args, int(ExactTitleName)), &items, &exact, &named); err != nil {
		return err
	}
	page.Total += items
	page.ExactTitlePrefix += exact
	page.Named = page.Named || named != 0
	return nil
}

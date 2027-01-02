package catalog

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/searchfile"
	"github.com/braedonsaunders/ether/internal/store"
)

// admission is what a search asks about the viewer: which of the titles found
// may they see. The database answers, by the rules of the page, each time.
//
// With nothing in memory every title it is asked about is two or three reads
// from the disk. A page asks about the titles it shows, whose rows it reads
// anyway. To count many, a viewer without limits sees every dated film and show
// but the exceptions, which one reading of some indexes names: then only a title
// that is an exception is asked about by itself.
type admission struct {
	c          *Catalog
	m          *titleMatches
	filters    []core.Filter
	policy     string // about title t
	args       []any
	told       bool
	plain      searchfile.Kind // the kinds for which the exceptions could be told
	exceptions titleSet
	limits     map[searchfile.Kind]int // the highest certificate a kind may have, where every filter has one
	answered   map[uint32]bool
}

func (c *Catalog) admissionOf(ctx context.Context, m *titleMatches, filters []core.Filter) (*admission, error) {
	policy, args, err := c.searchRootAdmission(ctx, filters, "t.key")
	a := &admission{c: c, m: m, filters: filters, policy: policy, args: args}
	for _, kind := range []searchfile.Kind{searchfile.Movie, searchfile.Show} {
		highest, limited := 0, true
		for _, f := range filtersOf(filters, rootKinds) {
			if searchKinds[string(f.Type)] != kind {
				continue
			}
			level := contentrating.EnforceLevelOf(f.MaxContentRating)
			limited = limited && f.MaxContentRating != "" && level != contentrating.Unrated
			highest = max(highest, int(level))
		}
		if limited && highest > 0 {
			if a.limits == nil {
				a.limits = map[searchfile.Kind]int{}
			}
			a.limits[kind] = highest
		}
	}
	return a, err
}

// out reports a film or show that is certainly over the viewer's limit, by its
// certificate in memory: it is not asked about. That is the first condition of
// the policy (browseConditions); the database has the last word on every title
// that is shown.
func (a *admission) out(ord uint32) bool {
	highest, limited := a.limits[a.m.snapshot.Kind(ord)]
	if !limited {
		return false
	}
	rating := a.m.snapshot.Rating(ord)
	return rating == 0 || rating > highest
}

// filtersOf returns the filters for titles of kinds. One without a type is for
// films and shows.
func filtersOf(filters []core.Filter, kinds searchfile.Kind) (of []core.Filter) {
	for _, f := range filters {
		if f.Type == "" && kinds == rootKinds {
			movie, show := f, f
			movie.Type, show.Type = core.TypeMovie, core.TypeShow
			of = append(of, movie, show)
		} else if searchKinds[string(f.Type)]&kinds != 0 {
			of = append(of, f)
		}
	}
	return of
}

// tell reads the exceptions, once for a search.
func (a *admission) tell(ctx context.Context) error {
	if a.told {
		return nil
	}
	a.told = true
	began := time.Now()
	defer func() { a.m.cost.exceptions += time.Since(began) }()
	roots := filtersOf(a.filters, rootKinds)
	if len(roots) == 0 || a.c.searchJudge.noExceptions {
		return nil
	}
	types, exceptions, args, ok := a.c.searchExceptions(ctx, roots)
	if !ok {
		return nil
	}
	a.exceptions = newTitleSet(a.m.snapshot.Len())
	db := a.c.metadataReader(ctx)
	if err := a.c.readMatchKeys(ctx, a.m.snapshot, store.PlanOnce(db, "SELECT DISTINCT key FROM ("+exceptions+") exceptions"), args, a.exceptions.add); err != nil {
		return err
	}
	for _, typ := range types {
		a.plain |= searchKinds[string(typ)]
	}
	return nil
}

// ask calls take for those of ords that the viewer may see. Within a search each
// title is asked about once.
func (a *admission) ask(ctx context.Context, ords []uint32, take func(uint32)) error {
	if len(ords) == 0 {
		return nil
	}
	s := a.m.snapshot
	rest := make([]uint32, 0, len(ords))
	for _, ord := range ords {
		kind := s.Kind(ord)
		answer, known := a.answered[ord]
		switch {
		case known:
			if answer {
				take(ord)
			}
		case a.out(ord):
		case kind&a.plain != 0 && !a.exceptions.has(ord):
			take(ord)
		case a.plain != 0 && kind&rootKinds != 0 && kind&a.plain == 0:
			// No filter asks for this kind.
		default:
			rest = append(rest, ord)
		}
	}
	if a.answered == nil {
		a.answered = map[uint32]bool{}
	}
	for _, ord := range rest {
		a.answered[ord] = false
	}
	// In the order of the rows, so that neighbours share a page.
	slices.Sort(rest)
	return a.c.judgeMatches(ctx, a.m, rest, a.policy, a.args, func(ord uint32) {
		a.answered[ord] = true
		take(ord)
	})
}

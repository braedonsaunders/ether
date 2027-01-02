package catalog

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// typeScope is the condition of the libraries that can hold typ. Libraries of
// the other type never match, and SQLite would still ask each title for all
// their rules.
func (u titleUnionScopes) typeScope(typ core.MediaType) (string, []any) { return u.scopeOf(typ, false) }

// closedTypeScope puts the rules to a title as one question whose parts SQLite
// can't look into. Over them it loses the order of an index.
func (u titleUnionScopes) closedTypeScope(typ core.MediaType) (string, []any) {
	return u.scopeOf(typ, true)
}

func (u titleUnionScopes) scopeOf(typ core.MediaType, closed bool) (string, []any) {
	var predicates []string
	var args []any
	for _, scope := range u.scopes {
		if scope.filter.Type == "" || scope.filter.Type == typ {
			predicates = append(predicates, "("+scope.where+")")
			args = append(args, scope.args...)
		}
	}
	if len(predicates) == 0 {
		return "", nil
	}
	where := "(" + strings.Join(predicates, " OR ") + ")"
	if closed {
		where = "CASE WHEN " + where + " THEN TRUE ELSE FALSE END"
	}
	if u.person != 0 {
		where += " AND " + browsePersonSQL
		args = append(args, u.person)
	}
	where, args, _ = sharedTitleUnionBounds(where, args, u.filters)
	return "t.type='" + string(typ) + "' AND t.adult=0 AND " + where, args
}

// titleUnionScopes is what each library admits, by library.
type titleUnionScopes struct {
	scopes  []titleUnionCountScope
	filters []core.Filter
	person  int64
}

// sharedMovieLabels are the labels a share limits the films of every library
// to. Nothing without one of them is in the union.
func (u titleUnionScopes) sharedMovieLabels() []string {
	var labels []string
	for _, scope := range u.scopes {
		f := scope.filter
		if f.Type != "" && f.Type != core.TypeMovie {
			continue
		}
		if len(f.IncludeCollectionNames) == 0 || labels != nil && !slices.Equal(labels, f.IncludeCollectionNames) {
			return nil
		}
		labels = f.IncludeCollectionNames
	}
	return labels
}

// labelledTitleUnion starts the films of a share that is limited to a label
// from the films that carry it, as a page of one library does. Read in order,
// a union with few of them went through every film there is, once for the page
// and once for the total.
func (c *Catalog) labelledTitleUnion(ctx context.Context, plan titleUnionPlan, q *core.BrowseQuery) (titleUnionPlan, error) {
	labels := plan.scopes.sharedMovieLabels()
	if len(labels) == 0 || len(plan.sources) == 0 || store.DialectOf(c.db) != store.SQLite {
		return plan, nil
	}
	share := core.Filter{Type: core.TypeMovie, IncludeCollectionNames: labels}
	if few, err := c.hasFewLabelledMovies(ctx, share); err != nil || !few {
		return plan, err
	}
	labelled := c.sqliteMovieLabelScope(share, "", nil, plan.now)
	movies, movieArgs := plan.scopes.typeScope(core.TypeMovie)
	movies = labelled.from + " WHERE " + movies
	shows, showArgs := plan.scopes.typeScope(core.TypeShow)
	plan.sources = slices.Clone(plan.sources)

	members := []string{labelled.with + " SELECT 1" + movies}
	memberArgs := append(slices.Clone(labelled.args), movieArgs...)
	if shows != "" {
		shows = " FROM catalog_titles t WHERE " + shows
		members = append(members, "SELECT 1"+shows)
		memberArgs = append(memberArgs, showArgs...)
	}
	for i := range members {
		members[i] = "SELECT 1 FROM (" + members[i] + ") type_members"
	}
	native := strings.Join(members, " UNION ALL ")
	plan.boundedNativeCountSQL = "SELECT COUNT(*) FROM (" + native + " LIMIT ?) matches"
	plan.boundedNativeCountArgs = append(slices.Clone(memberArgs), itemTotalCap+1)
	plan.sources[0].CountSQL = "SELECT COUNT(*) FROM (" + native + ") matches"
	plan.sources[0].CountArgs = memberArgs
	if q == nil {
		return plan, nil
	}

	var movie core.TitleBrowseRank
	if q.Sort == core.SortAdded {
		movie.SQL = "SELECT t.key AS rating_key, CASE WHEN t.release_known=1 AND t.released_ts<=? THEN t.released_ts END AS sort_value, t.sort_title" + movies
		movie.Args = append([]any{plan.now}, movieArgs...)
	} else {
		movie = c.catalogueTitleRank(*q, movies, movieArgs)
	}
	movie = core.TitleBrowseRank{SQL: labelled.with + " " + movie.SQL, Args: append(slices.Clone(labelled.args), movie.Args...)}
	ranks := []titleUnionSource{{TitleBrowseRank: movie, typ: core.TypeMovie}}
	for _, rank := range plan.nativeRanks {
		if rank.typ == core.TypeShow {
			ranks = append(ranks, rank)
		}
	}
	if len(ranks) == 1 && shows != "" {
		ranks = append(ranks, titleUnionSource{TitleBrowseRank: c.catalogueTitleRank(*q, shows, showArgs), typ: core.TypeShow})
	}
	plan.nativeRanks, plan.moviePopularityWhere = ranks, ""
	return plan, nil
}

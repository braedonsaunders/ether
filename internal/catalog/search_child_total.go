package catalog

import (
	"context"
	"database/sql"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A word like "the" stands in the names of tens of thousands of episodes, but in those of
// few series. Whether an episode counts depends on its own date and, for the rest, on its
// series: what the viewer may see of it, and the rating it inherits. So a total puts the
// episodes together that have the same series and the same facts of their own, and asks
// about the series once for each such group.

// childFacts are the columns of a season or episode that a rule about its series may read.
var childFacts = []string{"show_key", "content_rating", "content_rating_rank", "enforcement_rating", "collection_name", "key"}

// firstChildKey is below the keys of all seasons and episodes.
const firstChildKey = "3000000000000000"

// childKeyRules are the only questions about the key of a season or episode that a group
// can answer: whether it has a keyword or a tag of its own. Those that have one stand
// alone in their group.
func childKeyRules(alias string) []string {
	return []string{"(" + alias + ".key IN (SELECT ak.key FROM catalog_keywords ak ", "ot.key IN (t.key," + alias + ".key)", "ot.key=" + alias + ".key"}
}

// groupedBySeries reports whether show can be asked about a group of alias.
func groupedBySeries(alias, show string) bool {
	for _, column := range regexp.MustCompile(`\b`+alias+`\.([a-z_]+)`).FindAllStringSubmatch(show, -1) {
		if !slices.Contains(childFacts, column[1]) {
			return false
		}
	}
	for _, rule := range childKeyRules(alias) {
		show = strings.ReplaceAll(show, rule, "")
	}
	// Not the key of another table whose name ends like alias ("ce.key").
	return !regexp.MustCompile(`\b` + alias + `\.key\b`).MatchString(show)
}

// readTotalByKind is the total of a search that asks for seasons or episodes: theirs by
// series, and that of films and shows as a search for those alone has it. ok is false when
// it can't be told that way, or none are asked for.
func (c *Catalog) readTotalByKind(ctx context.Context, query string, filters []core.Filter, plugins []core.StoredPluginSearchRank,
	arms []storedPostingArm, ranks func(storedLexemeRankSource) (string, []any)) (total keptSearchTotal, ok bool, err error) {
	var roots []core.Filter
	var kinds []core.MediaType
	for _, f := range filters {
		switch f.Type {
		case core.TypeSeason, core.TypeEpisode:
			if !slices.Contains(kinds, f.Type) {
				kinds = append(kinds, f.Type)
			}
		default:
			roots = append(roots, f)
		}
	}
	db := c.metadataReader(ctx)
	for _, kind := range kinds {
		counted, ok, err := c.readChildTotal(ctx, db, kind, filters, arms, ranks)
		if err != nil || !ok {
			return keptSearchTotal{}, false, err
		}
		total.total, total.exact, total.named = total.total+counted.total, total.exact+counted.exact, total.named || counted.named
	}
	if len(kinds) == 0 {
		return keptSearchTotal{}, false, nil
	}
	if len(roots) > 0 || len(plugins) > 0 {
		var rootArms []storedPostingArm
		all, _ := ctx.Value(storedLexemeSourceKey{}).([]storedPostingArm)
		for _, arm := range all {
			if arm.kinds, _, _ = storedChildKinds(arm); arm.kinds != "" {
				rootArms = append(rootArms, arm)
			}
		}
		page, err := c.readSearchRootPage(context.WithValue(ctx, storedLexemeSourceKey{}, rootArms), query, nil, nil, roots, plugins, core.SearchPageOrder{}, 0, 0, nil)
		if err != nil {
			return keptSearchTotal{}, false, err
		}
		total.total, total.exact, total.named = total.total+page.Total, total.exact+page.ExactTitlePrefix, total.named || page.Named
	}
	return total, true, nil
}

type childTotal struct {
	total, exact int
	named        bool
}

// readChildTotal counts the seasons or the episodes of a search. ranks renders the hits of
// arms as the relation "ranks". ok is false when only a look at each of them can tell.
func (c *Catalog) readChildTotal(ctx context.Context, db *sql.DB, typ core.MediaType, filters []core.Filter, arms []storedPostingArm,
	ranks func(storedLexemeRankSource) (string, []any)) (out childTotal, ok bool, err error) {
	alias := map[core.MediaType]string{core.TypeEpisode: "e", core.TypeSeason: "s"}[typ]
	if alias == "" || c.childTotalsAlone || store.DialectOf(c.db) != store.SQLite {
		return out, false, nil
	}
	// Libraries of the catalogue ask an episode for its date, one of files for its
	// file. Each such rule about the episode itself is a fact of its group.
	var own []childRules
	var shows []string
	var showArgs []any
	for _, f := range filters {
		if f.Type != typ {
			continue
		}
		f = c.viewerPaging(ctx, f)
		f.SearchVisibility, f.SearchRestricted = true, core.CatalogViewerRestricted(ctx)
		if f.ChildVisibility == nil {
			policy := f
			f.ChildVisibility = &policy
		}
		var rules childRules
		if typ == core.TypeEpisode {
			rules, err = c.storedEpisodeRules(ctx, f)
		} else {
			rules, err = c.storedSeasonRules(ctx, f, true)
		}
		if err != nil {
			return out, false, err
		}
		show := forManyTitles(rules.show)
		if !groupedBySeries(alias, show) {
			return out, false, nil
		}
		rule := slices.IndexFunc(own, func(had childRules) bool {
			return slices.Equal(had.own, rules.own) && reflect.DeepEqual(had.ownArgs, rules.ownArgs)
		})
		if rule < 0 {
			rule, own = len(own), append(own, rules)
		}
		shows = append(shows, alias+".own_"+strconv.Itoa(rule)+"=1 AND EXISTS(SELECT 1 FROM catalog_titles t WHERE t.key="+alias+".show_key AND "+show+" LIMIT 1 OFFSET 0)")
		showArgs = append(showArgs, rules.showArgs...)
	}
	if len(shows) == 0 {
		return out, true, nil
	}
	var children []storedPostingArm
	for _, arm := range arms {
		kind := "'" + string(typ) + "'"
		if !arm.franchise && slices.Contains(strings.Split(arm.kinds, ","), kind) {
			arm.kinds = kind
			children = append(children, arm)
		}
	}
	if len(children) == 0 {
		return out, false, nil
	}
	prefix, args := ranks(c.renderStoredPostingRanks(ctx, children, "", nil, 0, true))
	columns := make([]string, len(childFacts))
	for i, column := range childFacts {
		columns[i] = alias + "." + column
	}
	columns[len(columns)-1] = "CASE WHEN " + alias + ".key IN (SELECT key FROM catalog_keywords WHERE key>=" + firstChildKey + ")" +
		" OR " + alias + ".key IN (SELECT key FROM catalog_owner_tags WHERE key>=" + firstChildKey + ") THEN " + alias + ".key ELSE 0 END AS key"
	columns = append(columns, "r.name_rank AS name_rank", "CASE WHEN r.name_rank>0 OR r.native_score>=0.83 OR r.credit_score>=0.83 THEN 1 ELSE 0 END AS named")
	giveWay, giveWayArgs, ended, err := c.totalGivesWay(ctx)
	if err != nil {
		return out, false, err
	}
	defer ended()
	ownWhere := ""
	for i, rules := range own {
		rule := strings.Join(rules.own, " AND ")
		if len(own) == 1 {
			// Where all libraries ask the same, the others needn't be grouped.
			ownWhere, rule = " AND "+rule, "1"
		}
		columns = append(columns, "CASE WHEN "+rule+" THEN 1 ELSE 0 END AS own_"+strconv.Itoa(i))
		args = append(args, rules.ownArgs...)
	}
	group := make([]string, len(columns))
	for i := range group {
		group[i] = strconv.Itoa(i + 1)
	}
	query := prefix + ", series AS MATERIALIZED (SELECT " + strings.Join(columns, ",") + ",COUNT(*) AS n" +
		" FROM ranks r CROSS JOIN catalog_titles " + alias + " ON " + alias + ".key=r.key WHERE " + searchWithoutAlias("r.key") +
		ownWhere + giveWay + " GROUP BY " + strings.Join(group, ",") + ")" +
		" SELECT COALESCE(SUM(n),0),COALESCE(SUM(CASE WHEN name_rank=? THEN n END),0),COALESCE(MAX(named),0) FROM series " + alias +
		" WHERE " + strings.Join(shows, " OR ")
	args = append(append(args, giveWayArgs...), int(core.ExactTitleName))
	args = append(args, showArgs...)
	var named int
	if err := db.QueryRowContext(ctx, store.PlanOnce(db, query), args...).Scan(&out.total, &out.exact, &named); err != nil {
		return out, false, err
	}
	out.named = named != 0
	return out, true, nil
}

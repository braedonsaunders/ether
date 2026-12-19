package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// indexedSeasonCoordinates reads the same published selection as
// readShowOrders. The coordinate join is a key lookup
// inside the count/page predicate and never hydrates a child title.
func (c *Catalog) indexedSeasonCoordinates(alias string) string {
	show := alias + ".show_key"
	if alias == "e" {
		show = "COALESCE(NULLIF(e.show_key,0),CASE WHEN e.key>=4000000000000000 AND e.key<5000000000000000 THEN 2000000000000000+(e.key-4000000000000000)/10000000 END)"
	}
	with := "WITH projected_order AS (" + c.selectedOrderSQL(show) + "),"
	byOrder := func(row string) string {
		return row + ".show_key=o.show_key AND " + row + ".provider=o.provider AND " + row + ".order_kind=o.order_kind"
	}
	if alias == "s" {
		return with + " coordinates AS (SELECT COALESCE(m.season,s.season) AS season_number,0 AS episode_number,COALESCE(m.title,s.title) AS season_name" +
			" FROM projected_order o LEFT JOIN catalog_order_seasons m ON " + byOrder("m") + " AND m.season_key=s.key) "
	}
	return with + " coordinates AS (SELECT COALESCE(m.season,e.season) AS season_number,COALESCE(m.episode,e.episode) AS episode_number,COALESCE(n.title,e.season_title) AS season_name" +
		" FROM projected_order o LEFT JOIN catalog_order_episodes m ON " + byOrder("m") + " AND m.episode_key=e.key" +
		" LEFT JOIN catalog_order_seasons n ON " + byOrder("n") + " AND n.season=m.season) "
}

func (c *Catalog) indexedSeasonCondition(alias string, policy *core.IndexedSeasonFilter) (string, []any, error) {
	if policy == nil {
		return "", nil, nil
	}
	dialect := store.DialectOf(c.db)
	number, name := alias+".season", alias+".season_title"
	if alias == "s" {
		name = alias + ".title"
	}
	projection := c.indexedSeasonCoordinates(alias)
	number, name = "season_number", "season_name"
	wrap := func(predicate string, args []any) (string, []any, error) {
		var conditions []string
		if predicate != "" {
			conditions = append(conditions, predicate)
		}
		if policy.SearchNumber != nil {
			conditions = append(conditions, number+"=?")
			args = append(args, *policy.SearchNumber)
		}
		if policy.RegularOnly && alias == "e" {
			conditions = append(conditions, number+"<>0")
		}
		if len(conditions) == 0 {
			return "", nil, nil
		}
		predicate = strings.Join(conditions, " AND ")
		return "(" + projection + "SELECT " + predicate + " FROM coordinates)", args, nil
	}
	// The whitespace set is Go's strings.TrimSpace. Retain a stored name
	// containing only whitespace as empty, rather than substituting a name.
	const spaces = "'\t\n\v\f\r \u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000'"
	fallbackName := "CASE WHEN " + number + "=0 THEN 'Specials' ELSE 'Season ' || CAST(" + number + " AS TEXT) END"
	trim := "TRIM"
	if dialect == store.Postgres {
		trim = "BTRIM"
	}
	name = trim + "(COALESCE(NULLIF(" + name + ",'')," + fallbackName + ")," + spaces + ")"
	folded := "unicode_lower(" + name + ")"
	specialName := "REPLACE(" + folded + ",'ſ','s')"
	if dialect == store.Postgres {
		folded = `(ether_search_lower(` + name + `) COLLATE "C")`
		// Match Go EqualFold's long-s spelling of the literal Specials.
		specialName = "REPLACE(" + folded + ",'ſ','s')"
	}
	special := "(" + number + "=0 OR " + specialName + "='specials')"

	if len(policy.Libraries) == 0 {
		if policy.ShowSpecials {
			return wrap("", nil)
		}
		return wrap("NOT "+special, nil)
	}

	// The numerically smallest applicable decision wins.
	const hideRule, showRule, customOn, customOff, defaultOn, defaultOff = "0", "1", "2", "3", "4", "5"
	builtin := defaultOff
	if policy.ShowSpecials {
		builtin = defaultOn
	}
	decisions := []string{"SELECT " + builtin + " AS decision"}
	switchCanHide := !policy.ShowSpecials
	var args []any
	for _, lib := range policy.Libraries {
		f, err := libraryfilter.CompilePolicy(lib.Rules, "show")
		if err != nil {
			return "", nil, err
		}
		fallback := builtin
		if lib.ShowSpecials != nil {
			fallback = customOff
			if *lib.ShowSpecials {
				fallback = customOn
			} else {
				switchCanHide = true
			}
		}
		if !f.HasSeasonRules() && fallback == builtin {
			continue
		}
		decision, values := f.SeasonDecisionSQL(dialect, number, folded, hideRule, showRule, fallback)
		query := "SELECT " + decision
		args = append(args, values...)
		if lib.Membership != nil {
			where, values, err := c.browseWhereMode(membershipFilter(*lib.Membership), true)
			if err != nil {
				return "", nil, err
			}
			query += " WHERE EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=" + alias + ".show_key AND " + where + " LIMIT 1 OFFSET 0)"
			args = append(args, values...)
		}
		decisions = append(decisions, query)
	}
	// Hide decisions always reject the row. Switches only affect specials.
	predicate := "(SELECT MIN(decision) FROM (" + strings.Join(decisions, " UNION ALL ") + ") AS season_decisions)"
	if !switchCanHide {
		return wrap(predicate+"<>"+hideRule, args)
	}
	return wrap(predicate+" NOT IN ("+hideRule+", CASE WHEN "+special+" THEN "+customOff+" ELSE -1 END, CASE WHEN "+special+" THEN "+defaultOff+" ELSE -1 END)", args)
}

func indexedSeasonMembershipUncacheable(policy *core.IndexedSeasonFilter) bool {
	if policy != nil {
		if len(policy.OrderChoices) > 0 {
			return true
		}
		for _, lib := range policy.Libraries {
			if lib.Membership != nil {
				return true
			}
		}
	}
	return false
}

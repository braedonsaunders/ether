package catalog

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/store"
)

// CanIndexSeasonFilter reports whether stored season coordinates and SQL text
// comparisons can reproduce the policy used on projected titles.
func (c *Catalog) CanIndexSeasonFilter(ctx context.Context, policy *core.IndexedSeasonFilter) (bool, error) {
	if store.DialectOf(c.db) == store.Postgres {
		// PostgreSQL LOWER depends on the database collation. Title rules
		// require Go's Unicode lowercase mapping in every locale.
		for _, lib := range policy.Libraries {
			for _, group := range lib.Rules {
				for _, rule := range group.Rules {
					if rule.Field == core.RuleFieldSeasonTitle {
						return false, nil
					}
				}
			}
		}
	}
	if !c.canProjectAlternateOrders() {
		return true, nil
	}
	var hasLayouts bool
	err := store.ScanRead(ctx, c.metadataReader(ctx), `SELECT EXISTS(SELECT 1 FROM catalog_order_seasons)`, nil, &hasLayouts)
	return !hasLayouts, err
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
		// Unicode simple case folding for the literal word “Specials”.
		specialName = "TRANSLATE(" + name + ",'SPECIALſ','specials')"
	}
	special := "(" + number + "=0 OR " + specialName + "='specials'"
	if alias == "e" {
		special += " OR (e.key<" + strconv.FormatInt(episodeKeyEnd, 10) + " AND e.key / 10000 % 1000=0)"
	}
	special += ")"

	if len(policy.Libraries) == 0 {
		if policy.ShowSpecials {
			return "", nil, nil
		}
		return "NOT " + special, nil, nil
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
		return predicate + "<>" + hideRule, args, nil
	}
	return predicate + " NOT IN (" + hideRule + ", CASE WHEN " + special + " THEN " + customOff + " ELSE -1 END, CASE WHEN " + special + " THEN " + defaultOff + " ELSE -1 END)", args, nil
}

func indexedSeasonMembershipUncacheable(policy *core.IndexedSeasonFilter) bool {
	if policy != nil {
		for _, lib := range policy.Libraries {
			if lib.Membership != nil {
				return true
			}
		}
	}
	return false
}

package catalog

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"

	"github.com/braedonsaunders/ether/internal/store"
)

// searchCreditFilter follows the search card's credit kind and displayed
// name. Negative predicates still admit titles with no such credits.
func (c *Catalog) searchCreditFilter(credit core.CreditFilter) (string, []any) {
	var match []string
	var args []any
	if len(credit.People) > 0 {
		match = append(match, "cr.person_tmdb IN ("+placeholders(len(credit.People))+")")
		for _, person := range credit.People {
			args = append(args, person)
		}
	}
	if len(credit.Names) > 0 {
		var names []string
		d := store.DialectOf(c.db)
		for _, name := range credit.Names {
			folded := strings.ToLower(strings.TrimSpace(name))
			names = append(names, store.FoldEqSQL(d, "TRIM(cr.name)", folded))
			args = append(args, folded)
		}
		match = append(match, "("+strings.Join(names, " OR ")+")")
	}
	if len(match) == 0 {
		return "", nil
	}
	where := "cr.key=t.key AND (" + strings.Join(match, " OR ") + ")"
	switch credit.Kind {
	case "cast", "writer", "director", "crew":
		where += " AND cr.kind=?"
		args = append(args, credit.Kind)
	}
	op := "EXISTS"
	if credit.Exclude {
		op = "NOT EXISTS"
	}
	return op + " (SELECT 1 FROM catalog_credits cr WHERE " + where + " LIMIT 1 OFFSET 0)", args
}

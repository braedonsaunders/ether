package pluginitems

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// A numeric range shelf (Home "Length 1-17") has no admission posting
// seek. A narrow range leads its arm from the range's postings through the
// admission primary key and drops the per-row range probe; the ordinary
// arm keeps the ordered band seek (gate run 50449805835, 2b56a595570d).
func TestShelfRangeLedArmSeeksPostings(t *testing.T) {
	ctx := context.Background()
	_, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite plan shape")
	}
	clause, skip, impossible := buildBrowseFacetClause(map[string]string{"length": "int"}, "length", []string{"1..17"}, false)
	if skip || impossible || !clause.isRange || len(shelfFacetSeeks(clause)) != 0 {
		t.Fatalf("range clause = %+v skip=%v impossible=%v", clause, skip, impossible)
	}
	cte, cteArgs := buildClauseDriverSQL(clause, false)
	var exists strings.Builder
	var existsArgs []any
	appendClauseExistsSQL(&exists, &existsArgs, clause, false)
	probe, probeArgs := clauseRangePostingProbe(clause)
	plan := browseQueryPlan{
		driver: &browseDriver{cteSQL: cte, cteArgs: cteArgs, existsSQL: exists.String(), existsArgs: existsArgs,
			rangeProbe: probe, rangeProbeArgs: probeArgs},
		libraryID:      7,
		shelfAdmission: shelfAdmissionRead{hash: "policy", levels: []string{"clip"}, bands: []int{0}},
	}
	where, args := "i.library_id + 0 = ? AND i.level = ? AND i.released>0", []any{int64(7), "clip"}
	for _, led := range []bool{false, true} {
		plan.shelfRangeLed = led
		query, bind := plan.shelfAdmissionPage(false, "i.item_ref,i.released", where, args, "i.released DESC, i.item_ref ASC", 21)
		if strings.Count(query, "?") != len(bind) {
			t.Fatalf("led=%v: %d placeholders, %d arguments\n%s", led, strings.Count(query, "?"), len(bind), query)
		}
		got := explainSQLitePlan(t, ctx, db, query, bind...)
		if !led {
			if !strings.Contains(got, "plugin_shelf_admission_released_desc") {
				t.Fatalf("band arm must seek the ordered admission band:\n%s", got)
			}
			continue
		}
		if strings.Contains(query, "f.item_ref = i.item_ref") {
			t.Fatalf("range-led arm still probes the range per row:\n%s", query)
		}
		if !strings.Contains(got, "plugin_item_fields_lookup_int") ||
			!strings.Contains(got, "sqlite_autoindex_plugin_shelf_admission_1 (library_id=? AND policy_hash=? AND item_ref=?)") {
			t.Fatalf("range-led arm must read the range postings, then the admission key:\n%s", got)
		}
		for _, step := range strings.Split(got, " | ") {
			if step = strings.TrimSpace(step); step == "SCAN a" || strings.HasPrefix(step, "SCAN f") || strings.HasPrefix(step, "SCAN i") {
				t.Fatalf("range-led arm scans a table:\n%s", got)
			}
		}
	}
	got := explainSQLitePlan(t, ctx, db, probe, append(append([]any(nil), probeArgs...), shelfRangePostingCeiling+1)...)
	if !strings.Contains(got, "plugin_item_fields_lookup_int") {
		t.Fatalf("range posting probe must read the range index:\n%s", got)
	}
}

package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// keptTotalKey names a list for itemtotal.Kept: by its rules and those of the viewer.
// Release rules let titles in as time goes by, and what is available changes all the
// time. Neither makes another list, so neither is in the key: they belong to the state.
func (c *Catalog) keptTotalKey(list string, f core.Filter, now int64) string {
	key := listName(f) + "|" + list + "|" + c.evidencePolicy()
	if hasConsoleGate(f) {
		if provider := c.consoleGateFilter.Load(); provider != nil {
			key += "|" + core.BrowseFilterKey(steadyFilter((*provider)(), now))
		} else if provider := c.consoleGatePolicies.Load(); provider != nil {
			movie, show := (*provider)()
			key += "|" + movie + "|" + show
		}
	}
	return key + "|" + core.BrowseFilterKey(steadyFilter(c.policyKeyFilter(f), now))
}

// listName tells for the log which kind of list one is. It says how many rules the list
// has and whether limits apply, never which.
func listName(filters ...core.Filter) string {
	var kinds []string
	rules, limits := 0, false
	for _, f := range filters {
		kind := string(cmp.Or(f.Type, "title")) + "s"
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
		limits = limits || f.MaxContentRating != "" || f.MinContentRating != "" || len(f.ExcludeContentRatings)+len(f.ExcludeGenres)+len(f.ExcludeKeywords)+
			len(f.ExcludeTags)+len(f.RequireViewerTags)+len(f.IncludeCollectionNames)+len(f.ExcludeCollectionNames)+len(f.ExcludeKeys) != 0
		f.Type, f.CatalogueSources, f.MaxContentRating, f.ExcludeContentRatings = "", nil, "", nil
		n, fields := 0, reflect.ValueOf(f)
		for i := range fields.NumField() {
			// What a list asks for is named for the wire, what Ether adds isn't.
			if fields.Type().Field(i).Tag.Get("json") != "-" && !fields.Field(i).IsZero() {
				n++
			}
		}
		rules = max(rules, n)
	}
	name := fmt.Sprintf("%s, rules: %d", strings.Join(kinds, " and "), rules)
	if len(filters) > 1 {
		name += fmt.Sprintf(", libraries joined: %d", len(filters))
	}
	if limits {
		name += ", with limits"
	}
	return name
}

// steadyFilter is f with its release dates as whole days before now, and without the
// revisions of what is available and of what another server holds or plays.
func steadyFilter(f core.Filter, now int64) core.Filter {
	const day = 24 * 60 * 60
	base := gateNowTS(f, now)
	for _, at := range []*int64{&f.MovieGateCutoff, &f.ShowGateCutoff, &f.GateSeedCutoff} {
		if *at != 0 {
			*at = 1 + (base-*at+day/2)/day
		}
	}
	f.GateNow, f.GateRev, f.SharedGateRevision = 0, 0, ""
	f.StepAsideRevision, f.StepAsideSessionKeys = 0, nil
	return f
}

// storedTotal is the total of a list of episodes or seasons. capped stops at the
// cap, all counts everything. first is a list's first page (see itemtotal.Kept). exact
// is false when the page has to show the end, known when total isn't just the cap.
func (c *Catalog) storedTotal(ctx context.Context, list string, show core.Filter, first bool, capped, all func(context.Context, core.Filter) (int, error)) (total int, known, exact bool, err error) {
	if total, err = cappedCount(ctx, func(ctx context.Context) (int, error) { return capped(ctx, show) }); err != nil || total <= itemTotalCap {
		return total, true, true, err
	}
	now, state := c.now().Unix(), ""
	if !c.storedBrowseUncacheable(show) && !directBrowseEvidence(show) && !otherBrowseEvidence(show) {
		state = fmt.Sprint(c.writeGen.Load(), "|", c.minuteBucket(), "|", c.browseCountKey(show), c.consoleGateKey(show), responseexpiry.Partition(ctx))
	}
	kept, current, ok := c.itemTotals.Exact(ctx, c.keptTotalKey(list, show, now), state, first,
		func(ctx context.Context) (int, error) {
			return all(core.WithExactListingTotal(core.WithoutBoundedItemTotals(ctx)), show)
		})
	if !ok {
		return total, false, false, nil
	}
	return kept, true, current, nil
}

// cappedCountPatience is how long a page counts up to the cap itself. Most lists that
// have an end below it are counted in a moment.
var cappedCountPatience = 500 * time.Millisecond

// cappedCount is a count up to the cap for a page. On a slow disk even that many titles
// can take longer than the request has. It counts as reached then, and itemtotal.Kept
// counts the list.
func cappedCount(ctx context.Context, count func(context.Context) (int, error)) (int, error) {
	short, cancel := context.WithTimeout(ctx, cappedCountPatience)
	defer cancel()
	total, err := count(short)
	if err != nil && short.Err() != nil && ctx.Err() == nil {
		return itemTotalCap + 1, nil
	}
	return total, err
}

// countItems counts all that countItemMatches stops at its cap.
func countItems(ctx context.Context, db *sql.DB, from string, args []any) (int, error) {
	var total int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&total)
	return total, err
}

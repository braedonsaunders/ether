package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// keptTotalKey names a list for itemtotal.Kept: by its rules and those of the viewer.
// Release rules let titles in as time goes by, and what is available changes all the
// time. Neither makes another list, so neither is in the key: they belong to the state.
func (c *Catalog) keptTotalKey(list string, f core.Filter, now int64) string {
	key := list + "|" + c.evidencePolicy()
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
	if total, err = capped(ctx, show); err != nil || total <= itemTotalCap {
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

// countItems counts all that countItemMatches stops at its cap.
func countItems(ctx context.Context, db *sql.DB, from string, args []any) (int, error) {
	var total int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*)"+from, args...).Scan(&total)
	return total, err
}

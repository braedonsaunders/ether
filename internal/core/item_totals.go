package core

import "context"

type boundedItemTotalsKey struct{}

// ItemTotalMatchLimit caps the SQL fallback when a maintained total cannot
// answer a client listing. The final row indicates that the cap was reached.
const ItemTotalMatchLimit = 1025

type itemTotalToldKey struct{}

// WithItemTotalTold says that the caller tells the list's exact total itself.
// The catalogue then doesn't count the same list a second time.
func WithItemTotalTold(ctx context.Context) context.Context {
	return context.WithValue(ctx, itemTotalToldKey{}, true)
}

// ItemTotalTold reports WithItemTotalTold.
func ItemTotalTold(ctx context.Context) bool {
	told, _ := ctx.Value(itemTotalToldKey{}).(bool)
	return told
}

type firstPageItemTotalKey struct{}

func WithFirstPageItemTotal(ctx context.Context) context.Context {
	return context.WithValue(ctx, firstPageItemTotalKey{}, true)
}

func FirstPageItemTotal(ctx context.Context) bool {
	stable, _ := ctx.Value(firstPageItemTotalKey{}).(bool)
	return stable
}

// WithBoundedItemTotals limits catalogue counts for client item listings.
// Internal callers that need exact totals use the ordinary context.
func WithBoundedItemTotals(ctx context.Context) context.Context {
	return context.WithValue(ctx, boundedItemTotalsKey{}, true)
}

// WithoutBoundedItemTotals counts everything again behind such a listing.
func WithoutBoundedItemTotals(ctx context.Context) context.Context {
	return context.WithValue(ctx, boundedItemTotalsKey{}, false)
}

func BoundedItemTotals(ctx context.Context) bool {
	bounded, _ := ctx.Value(boundedItemTotalsKey{}).(bool)
	return bounded
}

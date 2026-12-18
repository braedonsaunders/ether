package frontend

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

// SearchReadBudget leaves time in the one-second search target to render the response.
const SearchReadBudget = 850 * time.Millisecond

// SearchBudget shares a single cutoff across nested reads and leaves time
// for the frontend to project and encode the selected page.
func SearchBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, SearchReadBudget)
}

// StartSearchRead allows a source and its siblings to run concurrently.
// The buffered result lets a cancelled request leave independently.
func StartSearchRead[T any](ctx context.Context, run func(context.Context) T) <-chan T {
	out := make(chan T, 1)
	finish := perftrace.BeginBackgroundWork(ctx)
	go func() {
		defer finish()
		out <- run(ctx)
	}()
	return out
}

// ReadSearchResult keeps a completed result even when the deadline and its
// arrival are observed in the same turn.
func ReadSearchResult[T any](ctx context.Context, source <-chan T) T {
	select {
	case result := <-source:
		return result
	case <-ctx.Done():
		select {
		case result := <-source:
			return result
		default:
			core.SearchPendingFrom(ctx).Mark()
			var zero T
			return zero
		}
	}
}

type searchTitleCheckKey struct{}

// WithSearchTitleCheck supplies a supplemental title check before starting
// description work. The caller can share the completed plugin read with its
// normal result merger.
func WithSearchTitleCheck(ctx context.Context, check func(context.Context) bool) context.Context {
	return context.WithValue(ctx, searchTitleCheckKey{}, check)
}

func SearchSupplementNamesTitle(ctx context.Context) bool {
	check, _ := ctx.Value(searchTitleCheckKey{}).(func(context.Context) bool)
	return check != nil && check(ctx)
}

type searchViewKey struct{}

// WithSearchView selects a single published library for a ranked title read.
func WithSearchView(ctx context.Context, view string) context.Context {
	return context.WithValue(ctx, searchViewKey{}, view)
}

func SearchViewFrom(ctx context.Context) string {
	view, _ := ctx.Value(searchViewKey{}).(string)
	return view
}

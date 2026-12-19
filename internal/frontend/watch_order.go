package frontend

import (
	"context"
	"net/http"
)

// WatchOrderSuccessors is an optional Experience capability. A handled lookup
// with a nil title ends the curated sequence at this item.
type WatchOrderSuccessors interface {
	WatchOrderNext(context.Context, *Viewer, RatingKey, bool) (*Title, bool)
}

// MixedNextUp is opt-in because older players assume every answer is an episode.
func MixedNextUp(r *http.Request) bool {
	return r.URL.Query().Get("watchOrderNextUp") == "1"
}

func WatchOrderNext(ctx context.Context, exp any, viewer *Viewer, from RatingKey, mixed bool) (*Title, bool) {
	if source, ok := exp.(WatchOrderSuccessors); ok {
		return source.WatchOrderNext(ctx, viewer, from, mixed)
	}
	return nil, false
}

// WatchOrderHandoffs returns up to limit successors without revisiting
// membership for each edge when the experience supports a batched chain.
func WatchOrderHandoffs(ctx context.Context, exp any, viewer *Viewer, from RatingKey, mixed bool, limit int) ([]Title, bool) {
	if source, ok := exp.(interface {
		WatchOrderHandoffs(context.Context, *Viewer, RatingKey, bool, int) ([]Title, bool)
	}); ok {
		return source.WatchOrderHandoffs(ctx, viewer, from, mixed, limit)
	}
	var out []Title
	handled := false
	seen := map[RatingKey]bool{from: true}
	for len(out) < limit {
		next, ok := WatchOrderNext(ctx, exp, viewer, from, mixed)
		handled = handled || ok
		if !ok || next == nil || seen[next.Key] {
			break
		}
		out = append(out, *next)
		from = next.Key
		seen[from] = true
	}
	return out, handled
}

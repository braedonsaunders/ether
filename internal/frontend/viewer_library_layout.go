package frontend

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ViewerLibraryLayouts is implemented by an Experience whose Views apply a
// viewer's own library list preference: libraries they hid for themselves,
// adult libraries the owner has not turned on for them, and their own
// library order. A protocol that lists libraries from another source (Plex
// sections) asks it whether to narrow and order that list by Views.
type ViewerLibraryLayouts interface {
	ViewerLibraryLayoutActive(ctx context.Context, viewer *core.User) bool
}

// ViewerLibraryLayoutActive reports whether exp narrows or orders viewer's
// libraries for them. An Experience without the preference reports false.
func ViewerLibraryLayoutActive(ctx context.Context, exp any, viewer *core.User) bool {
	layouts, ok := exp.(ViewerLibraryLayouts)
	return ok && viewer != nil && !viewer.IsOwner && layouts.ViewerLibraryLayoutActive(ctx, viewer)
}

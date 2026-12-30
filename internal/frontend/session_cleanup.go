package frontend

import (
	"context"
	"time"
)

// StopAfterRequest lets an authorized stop finish while the player waits.
// After a disconnect, allow five more seconds to save the last position
// and release the session on its owning node.
func StopAfterRequest(parent context.Context, stop func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	defer cancel(nil)
	detach := context.AfterFunc(parent, func() {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			cancel(context.DeadlineExceeded)
		}
	})
	defer detach()
	return stop(ctx)
}

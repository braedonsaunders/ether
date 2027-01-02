package frontend

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestStopBudgetStartsAtDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		if err := StopAfterRequest(parent, func(ctx context.Context) error {
			time.Sleep(7 * time.Second) // the final position is still being written
			return ctx.Err()
		}); err != nil {
			t.Fatalf("connected player lost the final write: %v", err)
		}
		err := StopAfterRequest(parent, func(ctx context.Context) error {
			time.Sleep(7 * time.Second)
			disconnected := time.Now()
			disconnect()
			<-ctx.Done()
			if elapsed := time.Since(disconnected); elapsed != 5*time.Second {
				t.Fatalf("hung write stopped %v after disconnect", elapsed)
			}
			return context.Cause(ctx)
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hung write ended with %v", err)
		}
	})
}

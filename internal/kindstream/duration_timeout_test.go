package kindstream

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

// A container probe that runs out its own deadline says nothing about the
// content, but it must not become a bare context.DeadlineExceeded (a 502 with
// the copy never refused). It is a refusal of this copy, so the next candidate
// is tried; it is never a pass.
func TestVerifySourceDurationProbeTimeoutRefusesCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := core.PlayableSource{ID: "x", DurationSec: 258, DurationToleranceSec: 8}
		deps := Deps{ProbeMedia: func(ctx context.Context, _ core.PlayableSource, _ ByteSource) (*core.MediaInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		err := verifySourceDuration(context.Background(), src, nil, deps)
		if err == nil {
			t.Fatal("a timed-out probe must not pass the copy")
		}
		if !errors.Is(err, ErrPluginAnswer) {
			t.Fatalf("err = %v, want it to wrap ErrPluginAnswer", err)
		}
		if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrDurationProbeTimeout) {
			t.Fatalf("bare deadline: %v", err)
		}
		// The caller's own cancellation stays a cancellation.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := verifySourceDuration(ctx, src, nil, deps); !errors.Is(err, context.Canceled) || errors.Is(err, ErrPluginAnswer) {
			t.Fatalf("caller cancel: %v", err)
		}
	})
}

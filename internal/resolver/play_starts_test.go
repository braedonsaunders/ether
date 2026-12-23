package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep gives way to a play from the press on. Nobody waits for background work.
func TestPlayStarts(t *testing.T) {
	s := &Service{}
	resolve := func(ctx context.Context) { _, _ = s.Resolve(ctx, core.ResolveRequest{}) }
	resolve(t.Context())
	ahead, _ := core.WithSpeculative(core.WithExplicitPlay(t.Context()))
	resolve(ahead)
	if s.PlayStarts() {
		t.Fatal("nobody pressed")
	}
	end := s.plays.begin()
	if !s.PlayStarts() {
		t.Fatal("not while its source is looked for")
	}
	end()
	s.plays.last.Store(time.Now().Add(-playOpens).UnixNano())
	if s.PlayStarts() {
		t.Fatal("for ever")
	}
	if resolve(core.WithExplicitPlay(t.Context())); !s.PlayStarts() {
		t.Fatal("not while it opens")
	}
}

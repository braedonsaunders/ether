package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep gives way to a play from the press on. Nobody waits for background work.
func TestPlayStarts(t *testing.T) {
	now := time.Unix(1000, 0) // not the time of day
	s := &Service{now: func() time.Time { return now }}
	resolve := func(ctx context.Context) { _, _ = s.Resolve(ctx, core.ResolveRequest{}) }
	resolve(t.Context())
	ahead, _ := core.WithSpeculative(core.WithExplicitPlay(t.Context()))
	resolve(ahead)
	if s.PlayStarts() {
		t.Fatal("nobody pressed")
	}
	end := s.plays.begin(s.now)
	if !s.PlayStarts() {
		t.Fatal("not while its source is looked for")
	}
	end()
	if !s.PlayStarts() {
		t.Fatal("not while it opens")
	}
	if now = now.Add(playOpens); s.PlayStarts() {
		t.Fatal("for ever")
	}
	if resolve(core.WithExplicitPlay(t.Context())); !s.PlayStarts() {
		t.Fatal("not while it opens")
	}
}

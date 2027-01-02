package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// pressAgainAfter is how long a first press waits before it looks for a source
	// once more. The read itself has asked for two seconds by then, so what is in
	// the way is more than a hiccup, and Ether's own pause for the server is about
	// as long.
	pressAgainAfter = 3 * time.Second
	// pressAgainWithin is how late after the press that may begin. A viewer who has
	// waited longer gets the refusal.
	pressAgainWithin = 6 * time.Second
)

// pressAgain reports whether a viewer's press that found nothing to play is made once
// more by Ether, and has waited for it. Only a source that failed for a moment is worth
// it: a copy that is dead stays dead, and a server that is paused for longer won't be
// back. Without this the first press is refused and the second one plays.
func (m *Manager) pressAgain(ctx context.Context, s *session, pressed time.Time, err error) bool {
	if err == nil || ctx.Err() != nil || !core.ExplicitPlay(ctx) || core.IsSpeculative(ctx) || core.IsBackgroundCheck(ctx) ||
		s.caps.Download || s.caps.OriginalDownload || s.caps.BroadcastBitrateKbps > 0 {
		return false
	}
	until, now := core.SourcePausedUntil(err), time.Now()
	if until.IsZero() || until.Sub(now) > pressAgainAfter || now.Sub(pressed) > pressAgainWithin {
		return false
	}
	m.log.InfoContext(ctx, "the source failed for a moment; looking once more", "session", s.id, "in", pressAgainAfter, "err", err)
	defer core.SourceWaits(ctx)()
	return sleepWithin(ctx, nil, pressAgainAfter) == nil
}

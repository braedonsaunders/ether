package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// previewAllowance is the total earned for this play. Until five minutes
// only the ten-minute marks may spend it. Finer than a minute is held only.
func previewAllowance(watched, at time.Duration) int64 {
	minutes := int64(watched / time.Minute)
	if minutes < 2 || at < 0 || at%time.Minute != 0 || minutes < 5 && at%(10*time.Minute) != 0 {
		return 0
	}
	return (32 + 12*max(0, minutes-5)) << 20
}

// PreviewBudget grants one mark access to the session's allowance. Each
// request, redirects included, checks the play again before spending.
// A source change ends the grant but keeps the session's spending.
func (m *Manager) PreviewBudget(ctx context.Context, input string, at time.Duration) (context.Context, error) {
	g := m.generationFor(input)
	if g == nil {
		return nil, core.ErrNotAvailable
	}
	s := g.sess
	charge := func(ctx context.Context, resource, service string, n int64) error {
		if n >= 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if m.PreviewFetchReason(input) != "" {
				return core.ErrNotAvailable
			}
			if src, ok := g.from().(core.PreviewSource); n > 0 && (resource != "bytes" || !ok || src.PreviewService() != service) {
				return core.ErrNotAvailable
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if n >= 0 {
			if s.cur != g || s.closed || s.viewerState != "playing" {
				return core.ErrNotAvailable
			}
			left := previewAllowance(s.viewing.watched, at) - s.previewSpent
			if left <= 0 || n > left {
				return core.ErrBudgetExhausted
			}
		}
		s.previewSpent += n
		return nil
	}
	if err := charge(ctx, "", "", 0); err != nil {
		return nil, err
	}
	return core.WithQuotaBudget(ctx, charge), nil
}

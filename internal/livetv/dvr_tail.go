package livetv

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

func (s *Service) tryProviderAfterDVRWindow(ctx context.Context, account string, admit func(context.Context) error) error {
	err := admit(ctx)
	if errors.Is(err, ErrProviderBusy) && s.recorder.yieldFinalPiece(ctx, account) {
		return admit(ctx)
	}
	return err
}

// A viewer or another recording can reclaim an input immediately at the
// scheduled cutoff. Only the optional wait for the trailing piece can yield.
func (d *dvrRuntime) yieldFinalPiece(ctx context.Context, account string) bool {
	if d == nil || account == "" || ctx.Err() != nil ||
		ctx.Value(deviceSwitchKey{}) == nil && ctx.Value(dvrTuneKey{}) == nil {
		return false
	}
	type candidate struct {
		r  *dvrRecorder
		id string
	}
	now := d.s.o.Now().UnixNano()
	var candidates []candidate
	d.mu.Lock()
	for _, r := range d.active {
		if id, end := r.session.Load(), r.captureUntil.Load(); id != nil && end != 0 && end <= now {
			candidates = append(candidates, candidate{r, *id})
		}
	}
	d.mu.Unlock()
	for _, c := range candidates {
		s := d.s
		s.mu.Lock()
		ss := s.sessions[c.id]
		if ss == nil {
			s.mu.Unlock()
			continue
		}
		ss.mu.Lock()
		s.mu.Unlock()
		holds := !ss.closed && ss.holdsAccountLocked(account)
		user := &core.User{ID: ss.info.UserID}
		output := ss.broadcast
		ss.mu.Unlock()
		if !holds || ctx.Err() != nil || c.r.captureUntil.Load() > now {
			continue
		}
		c.r.mu.Lock()
		cancel := c.r.cancel
		c.r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		_ = s.stop(c.id, user, false, false)
		if output != nil {
			s.broadcasts.discardCold(output.broadcast)
		}
		return true
	}
	return false
}

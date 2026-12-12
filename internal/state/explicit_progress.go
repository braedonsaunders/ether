package state

import (
	"context"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s *State) explicitProgressAt(ctx context.Context, user int64, key core.RatingKey, w progressWrite) error {
	skipResume := w.skipResume || s.shouldSkipResume(ctx, key)
	return s.updateAt(ctx, user, []core.RatingKey{key}, w.at, func(cur *row, now time.Time) (bool, bool, []Event) {
		if !w.at.IsZero() && now.Before(cur.watchAt) {
			cur.skipSave = true
			return false, false, nil
		}
		complete := w.state == "explicit-complete"
		before := cur.ws.ViewOffset
		if w.duration > 0 {
			cur.ws.Duration = w.duration
		}
		switch w.state {
		case "explicit-resume":
			if skipResume {
				cur.ws.ViewOffset = 0
			} else {
				cur.ws.ViewOffset = w.offset
			}
			cur.ws.LastViewedAt = now
		case "explicit-complete":
			cur.ws.ViewOffset = 0
			cur.ws.ViewCount++
			cur.ws.LastViewedAt = now
		case "explicit-clear":
			cur.ws.ViewOffset = 0
		case "explicit-offline-clear":
			cur.ws.ViewOffset = 0
			cur.ws.ViewCount = 0
		}
		cur.ws.UpdatedAt = now
		cur.watchAt = now
		ev := Event{Kind: EventProgress, UserID: user, Key: key, Offset: w.offset, Duration: cur.ws.Duration, Completed: complete, State: w.timelineState, At: now}
		if complete {
			ev.Fraction = 1
			completion := ev
			completion.Kind = EventCompleted
			if ev.State != "" {
				// Close live playback while keeping the completed watch as
				// the sole event that describes the persisted change.
				ev.Kind = EventPlayback
				return key.Kind() != core.KindPlaylist, true, []Event{ev, completion}
			}
			return key.Kind() != core.KindPlaylist, true, []Event{completion}
		}
		if ev.Duration > 0 {
			ev.Fraction = min(float64(ev.Offset)/float64(ev.Duration), 1)
		}
		ev.ResumeSet, ev.Resume = !skipResume && cur.ws.ViewOffset != before, cur.ws.ViewOffset
		return false, false, []Event{ev}
	})
}

// applyProgressChain retains completion events while coalescing held positions.
func (s *State) applyProgressChain(ctx context.Context, k progressKey, w progressWrite) error {
	if w.before != nil {
		if err := s.applyProgressChain(ctx, k, *w.before); err != nil {
			return err
		}
	}
	// Retrying a partially flushed chain must not append the same history again.
	if !w.at.IsZero() && strings.HasPrefix(w.state, "explicit-") {
		var at int64
		err := s.db.QueryRowContext(ctx, `SELECT watch_at FROM state_watch WHERE user_id=? AND rating_key=?`, k.user, int64(k.key)).Scan(&at)
		if err == nil && !unixTime(at).Before(w.at) {
			return nil
		}
	}
	return s.progressAt(ctx, k.user, k.key, w)
}

// ApplyWatchMutation persists a decision already made by the caller's policy.
func (s *State) ApplyWatchMutation(ctx context.Context, user int64, key core.RatingKey, m frontend.WatchMutation) error {
	switch m.Kind {
	case "resume", "complete", "clear", "offline-clear":
	default:
		return core.ErrNotAvailable
	}
	return s.Progress(frontend.WithTimelineStatus(ctx, m.ReportedState), user, key, m.Offset, m.Duration, "explicit-"+m.Kind)
}

// ObservePlayback publishes a live report without writing resume or history.
func (s *State) ObservePlayback(ctx context.Context, user int64, key core.RatingKey, offset, duration time.Duration, status string) {
	if duration <= 0 || (key.Kind() != core.KindMovie && key.Kind() != core.KindEpisode) {
		return
	}
	switch status {
	case "playing", "buffering", "paused", "stopped":
		offset = min(max(offset, 0), duration)
		s.emit(Event{Kind: EventPlayback, UserID: user, Key: key, Offset: offset, Duration: duration,
			Fraction: float64(offset) / float64(duration), State: status, At: s.now().UTC(), Origin: originFrom(ctx)})
	}
}

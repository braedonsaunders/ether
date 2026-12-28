package state

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// ApplyOfflineProgress compares and writes in the same transaction, then
// publishes through the usual progress and completion journal.
func (s *State) ApplyOfflineProgress(ctx context.Context, user int64, key core.RatingKey, sample frontend.OfflineProgress) (frontend.TimelinePersistenceResult, error) {
	if sample.ObservedAt.IsZero() || sample.Position < 0 {
		return frontend.TimelinePersistenceResult{}, core.ErrNotAvailable
	}
	if sample.ReceivedAt.IsZero() {
		sample.ReceivedAt = s.now()
	}
	at := sample.ObservedAt
	if at.After(sample.ReceivedAt) {
		at = sample.ReceivedAt
	}
	w := progressWrite{
		kind: watchProgress, offset: sample.Position, duration: sample.Duration, state: "stopped",
		at: at.UTC(), origin: originFrom(ctx), offline: &sample,
	}
	var result frontend.TimelinePersistenceResult
	err := s.writeOrWait(ctx, user, key, w, func(ctx context.Context) error {
		result = frontend.TimelinePersistenceResult{}
		w := w
		w.offlineResult = &result
		return s.progressAt(ctx, user, key, w)
	}, func(before, after core.WatchStatus) {
		result = frontend.TimelinePersistenceResult{PlaybackState: "ignore", ViewOffset: after.ViewOffset, ViewCount: after.ViewCount}
		if after.LastViewedAt.Equal(before.LastViewedAt) && after.ViewOffset == before.ViewOffset && after.ViewCount == before.ViewCount {
			return
		}
		result.PlaybackState, result.Changed, result.Completed = "progress", true, after.ViewCount > before.ViewCount
		if result.Completed {
			result.PlaybackState = "complete"
		}
	})
	return result, err
}

// writeOrWait stores a position or a mark of an item. While the writer is held it waits in
// the queue, where every page sees it, and waiting is told how the item was and is. One that
// is older than what is there changes nothing.
func (s *State) writeOrWait(ctx context.Context, user int64, key core.RatingKey, w progressWrite, write func(context.Context) error, waiting func(before, after core.WatchStatus)) error {
	k := progressKey{user: user, key: key}
	return s.writeOrQueue(ctx, 1, write, func() error {
		status := func() (core.WatchStatus, error) {
			got, err := s.GetMany(ctx, user, []core.RatingKey{key})
			return got[key], err
		}
		before, err := status()
		if err != nil {
			return err
		}
		w.attribution = store.CaptureQueryAttribution(ctx)
		w.skipResume = s.shouldSkipResume(ctx, key)
		_, err = s.pending.put(k, pendingWrite{kind: watchProgress, progress: w})
		if errors.Is(err, core.ErrNotAvailable) || errors.Is(err, errPendingFull) {
			return write(ctx) // the queue is closed for this viewer, or full
		}
		if err != nil || waiting == nil {
			return err
		}
		after, err := status()
		if err == nil {
			waiting(before, after)
		}
		return nil
	})
}

// ResolveItemPlayback preserves an explicit position until the item is marked
// watched or the position reaches the playback completion threshold.
func ResolveItemPlayback(p frontend.ItemPlaybackPatch, duration time.Duration) (position *time.Duration, count *int, watched bool) {
	position, count = p.Position, p.PlayCount
	watched = p.Played != nil && *p.Played
	if p.Played != nil && !*p.Played {
		zero := 0
		count = &zero
	}
	if position != nil {
		watched = watched || ReachedWatchedThreshold(*position, duration)
	}
	if watched {
		zero := time.Duration(0)
		position = &zero
	}
	return
}

// PatchItemPlayback orders observations against both committed and held
// timeline writes before applying any part of their playback snapshot.
func (s *State) PatchItemPlayback(ctx context.Context, user int64, key core.RatingKey, patch frontend.ItemPlaybackPatch, duration time.Duration) error {
	at := s.now()
	if patch.LastPlayedAt != nil && patch.LastPlayedAt.Before(at) {
		at = *patch.LastPlayedAt
	}
	w := progressWrite{kind: watchProgress, state: "stopped", at: at.UTC(), duration: duration, origin: originFrom(ctx), patch: &patch}
	if patch.Position != nil {
		w.offset = *patch.Position
	}
	return s.writeOrWait(ctx, user, key, w, func(ctx context.Context) error { return s.progressAt(ctx, user, key, w) }, nil)
}

func patchChange(user int64, key core.RatingKey, w progressWrite) rowChange {
	return func(cur *row, now time.Time) (bool, bool, []Event) {
		if staleOfflineProgress(cur, now) {
			cur.skipSave = true
			return false, false, nil
		}
		before, previousCount := cur.ws.ViewOffset, cur.ws.ViewCount
		duration := cur.ws.Duration
		if duration <= 0 {
			duration = w.duration
		}
		completed := cur.applyPatch(w, now).completed
		ev := Event{Kind: EventProgress, UserID: user, Key: key, Offset: cur.ws.ViewOffset, Duration: duration,
			State: "stopped", At: now, Offline: true, ResumeSet: before != cur.ws.ViewOffset, Resume: cur.ws.ViewOffset}
		if completed {
			ev.Kind, ev.Completed, ev.Fraction = EventCompleted, true, 1
		} else if previousCount > 0 && cur.ws.ViewCount == 0 {
			ev.Kind = EventUnscrobble
		}
		return completed, completed, []Event{ev}
	}
}

func (cur *row) applyPatch(w progressWrite, now time.Time) watchEffect {
	patch := w.patch
	duration := cur.ws.Duration
	if duration <= 0 {
		duration = w.duration
	}
	position, count, watched := ResolveItemPlayback(*patch, duration)
	previousCount := cur.ws.ViewCount
	if count != nil {
		cur.ws.ViewCount = *count
	}
	switch {
	case watched:
		applyWatchTransition(cur, completeWatch, 0, max(1, cur.ws.ViewCount))
	case position != nil:
		applyWatchTransition(cur, beginWatch, *position, 0)
	case count != nil && *count == 0:
		resume := cur.ws.ViewOffset
		applyWatchTransition(cur, unwatch, 0, 0)
		cur.ws.ViewOffset = resume // A count-only patch leaves the position alone.
	case count != nil:
		cur.counted = cur.ws.ViewCount > 0
	}
	if w.played() {
		cur.ws.Duration = duration // a mark alone tells nothing of a play
	}
	if patch.LastPlayedAt != nil || patch.Position != nil || watched {
		cur.ws.LastViewedAt = now
	}
	cur.watchAt = now
	if now.After(cur.ws.UpdatedAt) {
		cur.ws.UpdatedAt = now
	}
	return watchEffect{applied: true, completed: cur.ws.ViewCount > previousCount, offset: cur.ws.ViewOffset}
}

func staleOfflineProgress(cur *row, at time.Time) bool {
	return !at.After(cur.ws.LastViewedAt) || !at.After(cur.watchAt)
}

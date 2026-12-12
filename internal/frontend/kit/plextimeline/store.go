// Package timeline owns the PMS session crossing and resume policy.
package timeline

import (
	"container/list"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// resumeAfterSeconds is the owner's "keep a resume point from" setting. A Plex
// timeline keeps a resume point once playback passes one minute; an owner
// setting replaces that minute, as it replaces the default on other frontends.
var resumeAfterSeconds atomic.Int64

// SetResumeAfter sets the owner's threshold in seconds; 0 restores one minute.
func SetResumeAfter(seconds int) {
	if seconds < 0 {
		seconds = 0
	}
	resumeAfterSeconds.Store(int64(seconds))
}

// Writer binds a frontend-owned session cache to shared persistence.
type Writer struct {
	frontend.State
	Store *Store
	Now   func() time.Time
}

func (w Writer) TouchParents(ctx context.Context, user int64, key frontend.RatingKey, at time.Time, complete bool) error {
	if p, ok := w.State.(frontend.ParentToucher); ok {
		return p.TouchParents(ctx, user, key, at, complete)
	}
	return nil
}
func (w Writer) RestoreContinue(ctx context.Context, user int64, key frontend.RatingKey) error {
	if p, ok := w.State.(frontend.ContinueRestorer); ok {
		return p.RestoreContinue(ctx, user, key)
	}
	return nil
}

type playID struct {
	user            int64
	client, session string
	playlist        bool
}
type timelinePlay struct {
	key                          frontend.RatingKey
	queue                        string
	position                     time.Duration
	duration                     time.Duration
	progressed, complete, closed bool
	at                           time.Time
}
type Store struct {
	mu     sync.Mutex
	plays  map[playID]timelinePlay
	queues map[timelineOrder]*list.List
}

type timelineOrder struct {
	play   playID
	item   frontend.RatingKey
	byItem bool
}

// enter joins the FIFO for one playback track or one viewer/item. Each
// operation signals its successor on completion. The mutex protects the
// queue and latch maps only.
func (s *Store) enter(ctx context.Context, id timelineOrder) (func(), error) {
	ready := make(chan struct{})
	s.mu.Lock()
	if s.queues == nil {
		s.queues = make(map[timelineOrder]*list.List)
	}
	q := s.queues[id]
	if q == nil {
		q = list.New()
		s.queues[id] = q
	}
	entry := q.PushBack(ready)
	if q.Front() == entry {
		close(ready)
	}
	s.mu.Unlock()

	finish := func() {
		s.mu.Lock()
		first := q.Front() == entry
		q.Remove(entry)
		if q.Len() == 0 {
			delete(s.queues, id)
		} else if first {
			close(q.Front().Value.(chan struct{}))
		}
		s.mu.Unlock()
	}
	select {
	case <-ready:
		return finish, nil
	case <-ctx.Done():
		finish()
		return nil, ctx.Err()
	}
}

// TimelineStore applies the session-local crossing and resume rules measured on PMS.
// The media and playlist tracks are independent. The cache has a fixed bound;
// its cost depends on active clients, never the catalogue's size.
func (s Writer) StoreTimeline(ctx context.Context, user int64, key frontend.RatingKey, offset, duration time.Duration, status, queue string, offline *int) (frontend.TimelinePersistenceResult, error) {
	origin := frontend.WatchOriginFrom(ctx)
	id := playID{user, origin.ClientID, origin.SessionID, key.Kind() == frontend.KindPlaylist}
	if offline == nil {
		release, err := s.Store.enter(ctx, timelineOrder{play: id})
		if err != nil {
			return frontend.TimelinePersistenceResult{}, err
		}
		defer release()
	}
	release, err := s.Store.enter(ctx, timelineOrder{play: playID{user: user}, item: key, byItem: true})
	if err != nil {
		return frontend.TimelinePersistenceResult{}, err
	}
	defer release()
	cur, err := s.Get(ctx, user, key)
	if err != nil {
		return frontend.TimelinePersistenceResult{}, err
	}
	out := frontend.TimelinePersistenceResult{PlaybackState: "ignore", ViewOffset: cur.ViewOffset, ViewCount: cur.ViewCount}
	if offline != nil {
		if *offline < 0 {
			return out, nil
		}
		mode := "offline-clear"
		out.PlaybackState = "complete"
		if *offline > 0 {
			mode = "complete"
			out.PlaybackState = "complete"
			out.Completed = true
			out.ViewCount++
		} else if cur.ViewCount == 0 {
			return out, nil
		}
		err = s.apply(ctx, user, key, offset, duration, mode, "")
		out.Changed = err == nil
		out.ViewOffset = 0
		if *offline == 0 {
			out.ViewCount = 0
		}
		return out, err
	}
	s.Store.mu.Lock()
	if s.Store.plays == nil {
		s.Store.plays = make(map[playID]timelinePlay)
	}
	prior, hadPrior := s.Store.plays[id]
	play := prior
	if play.key != key || play.queue != queue {
		play = timelinePlay{key: key, queue: queue}
	}
	previous := play.position
	now := s.Now()
	play.at = now
	if duration > 0 {
		play.duration = duration
	}
	mode := ""
	eligible := core.ResumeEligible(offset, duration, time.Duration(resumeAfterSeconds.Load())*time.Second, true)
	if duration > 0 {
		threshold := time.Duration(duration.Milliseconds()*9/10) * time.Millisecond
		nearEnd := offset >= threshold
		if !nearEnd {
			play.complete = false
			play.closed = false
			if eligible {
				play.progressed = true
			}
		}
		crossing := nearEnd && previous > 0 && previous < threshold && !play.complete && !play.closed
		if crossing {
			play.complete = true
			play.progressed = true
			mode = "complete"
			out.Completed = true
			out.ViewCount++
			out.ViewOffset = 0
		}
		switch {
		case play.complete && !play.closed:
			out.PlaybackState = "complete"
		case play.closed:
			out.PlaybackState = "ignore"
		case play.progressed:
			out.PlaybackState = "progress"
		}
		if mode == "" && !nearEnd && eligible && offset != cur.ViewOffset {
			mode = "resume"
			out.ViewOffset = offset
		} else if mode == "" && !nearEnd && !eligible && play.progressed && status != "stopped" && cur.ViewOffset != 0 {
			mode = "clear"
			out.ViewOffset = 0
		}
	}
	play.position = offset
	if status == "stopped" {
		if play.complete {
			play.closed = true
		}
		play.progressed = eligible && (play.progressed || play.complete)
	}
	// Refused requests never reach this function. Missing duration is a no-op.
	s.Store.plays[id] = play
	if len(s.Store.plays) > 4096 {
		var oldest playID
		var at time.Time
		for k, p := range s.Store.plays {
			if at.IsZero() || p.at.Before(at) {
				oldest, at = k, p.at
			}
		}
		delete(s.Store.plays, oldest)
	}
	s.Store.mu.Unlock()
	if mode == "" {
		if observer, ok := s.State.(frontend.PlaybackObserver); ok {
			observer.ObservePlayback(ctx, user, key, offset, play.duration, status)
		}
	}
	if mode != "" {
		err = s.apply(ctx, user, key, offset, duration, mode, status)
		out.Changed = err == nil
		if err != nil && mode == "complete" {
			// Keep the last below-threshold position so the next heartbeat
			// crosses again and retries the completion.
			s.Store.mu.Lock()
			if p, ok := s.Store.plays[id]; ok && p.at.Equal(now) {
				if hadPrior {
					s.Store.plays[id] = prior
				} else {
					delete(s.Store.plays, id)
				}
			}
			s.Store.mu.Unlock()
			return frontend.TimelinePersistenceResult{PlaybackState: "ignore", ViewOffset: cur.ViewOffset, ViewCount: cur.ViewCount}, err
		}
	}
	return out, err
}

func (s Writer) apply(ctx context.Context, user int64, key frontend.RatingKey, offset, duration time.Duration, kind, status string) error {
	writer, ok := s.State.(frontend.WatchMutationWriter)
	if !ok {
		return frontend.ErrNotAvailable
	}
	return writer.ApplyWatchMutation(ctx, user, key, frontend.WatchMutation{Kind: kind, Offset: offset, Duration: duration, ReportedState: status})
}

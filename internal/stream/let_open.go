package stream

import (
	"sync"
	"time"
)

// While somebody waits for a picture, a running film orders only what its own
// player reads within the next seconds. The rest would take the connections and
// the line the other title needs. Held back is what is not ordered yet, so it
// keeps no worker busy, and nobody can come to wait for it.
//
// Somebody waits from Play or a jump until a few seconds of film are in hand.
// Neither that nor the film held back goes on for longer than letOpenAtMost: on
// a line that cannot carry both, for a player that never holds much, or while a
// title goes through one copy after the other, the running film would otherwise
// lose its reserve.
const (
	// comfortable is how long before the player reads an article it can still
	// be ordered in peace.
	comfortable = 10 * time.Second
	// letOpenAtMost is how long one Play, jump or opening article counts, and
	// how long a film is held back until nobody has waited for as long.
	letOpenAtMost = 15 * time.Second
	// letOpenCheck is how often a film looks whether it may order again.
	letOpenCheck = 250 * time.Millisecond
)

// noteOpening counts an article a title needs to open until it is called back.
func (e *Engine) noteOpening() (done func()) {
	e.openings.Add(1)
	end := sync.OnceFunc(func() { e.openings.Add(-1) })
	t := time.AfterFunc(letOpenAtMost, end)
	return func() {
		t.Stop()
		end()
	}
}

// anotherWaits reports whether a title is being opened, or somebody waits for
// the picture of one other than self's.
func (e *Engine) anotherWaits(self *source) bool {
	if e.openings.Load() > 0 {
		return true
	}
	if e.active.Load() <= 1 {
		return false
	}
	now := time.Now().UnixNano()
	found := false
	e.sources.Range(func(k, _ any) bool {
		s := k.(*source)
		found = s != self && s.waitsUntil.Load() > now && !s.playPaused.Load() && s.ctx.Err() == nil
		return !found
	})
	return found
}

// letOpen adds up how long a film has been held back.
type letOpen struct {
	mu   sync.Mutex
	last time.Time // when somebody was last seen waiting
	held time.Duration
}

// may reports whether the film is held back once more, now that somebody waits.
// Between two copies nobody waits for a moment, so a short gap ends nothing.
func (l *letOpen) may(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch gap := now.Sub(l.last); {
	case gap >= letOpenAtMost:
		l.held = 0
	case gap <= 2*letOpenCheck:
		l.held += gap
	}
	l.last = now
	return l.held < letOpenAtMost
}

// holdsBack reports whether the article at off is left for later because
// another title waits for its picture.
func (s *source) holdsBack(c *cursor, off int64) bool {
	return s.untilRead(c, off) > comfortable && s.e.anotherWaits(s) && s.lets.may(time.Now())
}

// orderLater has the near read-ahead look again soon.
func (s *source) orderLater() {
	if s.letsOpen.Swap(true) {
		return
	}
	time.AfterFunc(letOpenCheck, func() {
		s.letsOpen.Store(false)
		s.kickReadAhead()
	})
}

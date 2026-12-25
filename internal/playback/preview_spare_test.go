package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type spareSource struct {
	controlledDeliverySource
	busy bool
}

func (s *spareSource) SpareReady() bool                                    { return !s.busy }
func (*spareSource) ReadSpareContext(context.Context, []byte, int64) error { return nil }

// A preview of a part nobody has watched may ask the service only while every
// play is well and the film's source has time to spare.
func TestSpareReadReady(t *testing.T) {
	const film = 800_000 // bytes a second
	type rig struct {
		h        *harness
		s, other *session
		g        *generation
		src      *spareSource
	}
	locked := func(s *session, do func()) {
		s.mu.Lock()
		defer s.mu.Unlock()
		do()
	}
	deliver := func(r *rig, times float64) {
		r.src.set(core.SourceDelivery{Bytes: int64(10 * times * film), Fetches: 20, Busy: 10 * time.Second})
	}
	for name, c := range map[string]struct {
		change func(r *rig)
		ready  bool
	}{
		"a healthy play":              {func(*rig) {}, true},
		"a source just fast enough":   {func(r *rig) { deliver(r, 1.25) }, true},
		"a source as fast as it goes": {func(r *rig) { deliver(r, 1.1) }, false},
		"a very fast source": {func(r *rig) {
			r.src.set(core.SourceDelivery{Bytes: 10 * film, Fetches: 2, Busy: 100 * time.Millisecond})
		}, true},
		"a film that is all here":    {func(r *rig) { r.src.set(core.SourceDelivery{}) }, true},
		"a source that is silent":    {func(r *rig) { r.src.set(core.SourceDelivery{InFlight: 1, Busy: 10 * time.Second}) }, false},
		"no rate yet":                {func(r *rig) { r.s.resetSpeed(r.h.clock.Now().Add(-time.Hour), time.Second) }, false},
		"a source that has no time":  {func(r *rig) { r.src.busy = true }, false},
		"a paused play":              {func(r *rig) { locked(r.s, func() { r.s.viewerState = "paused" }) }, false},
		"a buffering play":           {func(r *rig) { locked(r.s, func() { r.s.viewerState = "buffering" }) }, false},
		"a viewer who has just come": {func(r *rig) { locked(r.s, func() { r.s.viewing.watched = 29 * time.Second }) }, false},
		"a player that went silent":  {func(r *rig) { locked(r.s, func() { r.s.viewerAt = r.h.clock.Now().Add(-31 * time.Second) }) }, false},
		"a player at the service": {func(r *rig) {
			locked(r.s, func() { r.s.redirect = redirectAttempt{host: "x", confirmed: true} })
		}, false},
		"a player on its way there":    {func(r *rig) { locked(r.s, func() { r.s.redirect = redirectAttempt{host: "x"} }) }, false},
		"after a skip":                 {func(r *rig) { locked(r.s, func() { r.s.directFillUntil = r.h.clock.Now().Add(time.Second) }) }, false},
		"after a skip in a conversion": {func(r *rig) { r.s.noteSpeedSeek(r.h.clock.Now(), time.Second) }, false},
		"after another play's skip": {func(r *rig) {
			r.other.noteReadPos(1000, 10, r.h.clock.Now(), time.Minute)
			r.other.noteReadPos(9000, 10, r.h.clock.Now(), time.Minute)
		}, false},
		"a source that hangs while nothing is asked for": {func(r *rig) {
			r.src.set(core.SourceDelivery{})
			r.g.reads.begin(r.h.clock.Now().Add(-spareBlocked))
		}, false},
		"a version being switched": {func(r *rig) {
			r.h.m.mu.Lock()
			defer r.h.m.mu.Unlock()
			r.h.m.pendingVersionSwitches++
		}, false},
		"another play without a byte": {func(r *rig) { r.other.bytes.Store(0) }, false},
		"another one that will never have any": {func(r *rig) {
			r.other.bytes.Store(0)
			locked(r.other, func() { r.other.redirect = redirectAttempt{host: "x", confirmed: true} })
		}, true},
		"another one that has ended without any": {func(r *rig) {
			r.other.bytes.Store(0)
			locked(r.other, func() { r.other.stopAt = r.h.clock.Now() })
		}, true},
		"a stall lately": {func(r *rig) {
			locked(r.s, func() { r.g.stallTimes[2] = r.h.clock.Now().Add(-spareAfter + time.Second) })
		}, false},
		"a stall long ago": {func(r *rig) {
			locked(r.s, func() { r.g.stallTimes[2] = r.h.clock.Now().Add(-spareAfter) })
		}, true},
		"a read without an end":    {func(r *rig) { r.g.deadRead.Store(&sourceRead{}) }, false},
		"a read that waits":        {func(r *rig) { r.g.reads.begin(r.h.clock.Now().Add(-spareBlocked)) }, false},
		"a read that is under way": {func(r *rig) { r.g.reads.begin(r.h.clock.Now().Add(-time.Second)) }, true},
		"another play that stalls": {func(r *rig) {
			locked(r.other, func() { r.other.viewerState, r.other.exp.bufferingSince = "buffering", r.h.clock.Now() })
		}, false},
		"another play that is slow": {func(r *rig) {
			r.other.speedMu.Lock()
			defer r.other.speedMu.Unlock()
			r.other.deliverySlowChecks.slowChecks = 1
		}, false},
		"another play from a new source": {func(r *rig) { r.other.resetSpeed(r.h.clock.Now(), time.Second) }, false},
		"another play that is paused": {func(r *rig) {
			locked(r.other, func() { r.other.viewerState, r.other.exp.stalled = "paused", true })
		}, true},
		"a play being opened": {func(r *rig) {
			r.h.m.mu.Lock()
			defer r.h.m.mu.Unlock()
			r.h.m.pendingN++
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"}, func(h *harness, o *Options) { o.SpeedCheckInterval = time.Hour })
			r := &rig{h: h, s: h.m.lookup(h.prepare(owner, movieKey, "one").ID), other: h.m.lookup(h.prepare(owner, movieKey, "two").ID)}
			r.g = r.s.current()
			for _, s := range []*session{r.s, r.other} {
				select {
				case <-s.current().indexReady:
				case <-time.After(10 * time.Second):
					t.Fatal("index fill never finished")
				}
				s.bytes.Store(1)
				locked(s, func() { s.viewerState = "playing" })
			}
			r.src = &spareSource{controlledDeliverySource: controlledDeliverySource{MediaSource: r.g.src}}
			r.g.src = r.src
			h.clock.Advance(time.Hour)
			r.s.recordDelivery(core.SourceDelivery{}, h.clock.Now())
			h.clock.Advance(10 * time.Second)
			locked(r.s, func() { r.s.viewing.watched, r.s.viewerAt = spareWatched, h.clock.Now() })
			deliver(r, 3)
			c.change(r)
			if got := h.m.SpareReadReady(h.m.InputURL(r.s.id)); got != c.ready {
				t.Errorf("ready: %v, want %v", got, c.ready)
			}
		})
	}
	t.Run("a title without such reads", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"})
		if h.m.SpareReadReady(h.m.InputURL(h.prepare(owner, movieKey, "one").ID)) || h.m.SpareReadReady("http://127.0.0.1/src/a/b") {
			t.Error("ready")
		}
	})
}

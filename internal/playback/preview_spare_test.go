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

// spareOutput is the output of an encoder that somebody watches.
type spareOutput struct {
	core.HLSSession
	seek time.Time
}

func (o *spareOutput) RecoveryBuffer() core.RecoveryBuffer {
	return core.RecoveryBuffer{SeekAt: o.seek}
}

// A preview of a part nobody has watched may ask the service only while every
// play of any kind is proved well and the film's source has time to spare.
func TestSpareReadReady(t *testing.T) {
	const film = 800_000 // bytes a second
	type rig struct {
		h        *harness
		s, other *session // s has the film
		g        *generation
		src      *spareSource
		output   *spareOutput // of the other play, if it is converted
	}
	locked := func(s *session, do func()) {
		s.mu.Lock()
		defer s.mu.Unlock()
		do()
	}
	speed := func(s *session, do func()) {
		s.speedMu.Lock()
		defer s.speedMu.Unlock()
		do()
	}
	deliver := func(r *rig, times float64) {
		r.src.set(core.SourceDelivery{Bytes: int64(10 * times * film), Fetches: 20, Busy: 10 * time.Second})
	}
	check := func(t *testing.T, want bool, kind, change func(r *rig)) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"}, func(h *harness, o *Options) { o.SpeedCheckInterval = time.Hour })
		r := &rig{h: h, s: h.m.lookup(h.prepare(owner, movieKey, "one").ID), other: h.m.lookup(h.prepare(owner, movieKey, "two").ID)}
		h.m.deps.HLSLookup = func(id string) (core.HLSSession, bool) {
			if r.output == nil || id != r.other.id {
				return nil, false
			}
			return r.output, true
		}
		r.g = r.s.current()
		r.src = &spareSource{controlledDeliverySource: controlledDeliverySource{MediaSource: r.g.src}}
		for _, s := range []*session{r.s, r.other} {
			select {
			case <-s.current().indexReady:
			case <-time.After(10 * time.Second):
				t.Fatal("index fill never finished")
			}
		}
		r.g.src = r.src
		h.clock.Advance(time.Hour)
		r.s.recordDelivery(core.SourceDelivery{}, h.clock.Now())
		h.clock.Advance(10 * time.Second)
		for _, s := range []*session{r.s, r.other} {
			s.mediaBytes.Store(1)
			locked(s, func() {
				s.decision = core.DecisionDirectPlay
				s.viewerState, s.viewerAt, s.viewing.watched = "playing", h.clock.Now(), spareWatched
			})
		}
		deliver(r, 3)
		if kind != nil {
			kind(r)
		}
		change(r)
		if got := h.m.SpareReadReady(h.m.InputURL(r.s.id)); got != want {
			t.Errorf("ready: %v, want %v", got, want)
		}
		r.output = nil // the end of the plays needs a whole one
	}

	// The film itself, and what the source has to spare.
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
		"a film that is all here":   {func(r *rig) { r.src.set(core.SourceDelivery{}) }, true},
		"a source that is silent":   {func(r *rig) { r.src.set(core.SourceDelivery{InFlight: 1, Busy: 10 * time.Second}) }, false},
		"no rate yet":               {func(r *rig) { r.s.resetSpeed(r.h.clock.Now().Add(-time.Hour), time.Second) }, false},
		"a source that has no time": {func(r *rig) { r.src.busy = true }, false},
		"a paused film":             {func(r *rig) { locked(r.s, func() { r.s.viewerState = "paused" }) }, false},
		"a source that hangs while nothing is asked for": {func(r *rig) {
			r.src.set(core.SourceDelivery{})
			r.g.reads.begin(r.h.clock.Now().Add(-spareBlocked))
		}, false},
		"a version being switched": {func(r *rig) {
			r.h.m.mu.Lock()
			defer r.h.m.mu.Unlock()
			r.h.m.pendingVersionSwitches++
		}, false},
		"a play being opened": {func(r *rig) {
			r.h.m.mu.Lock()
			defer r.h.m.mu.Unlock()
			r.h.m.pendingN++
		}, false},
		"somebody who watches Live TV": {func(r *rig) {
			if err := r.h.m.BeginChannel(owner, core.ClientCaps{ClientID: "tv"}, "live-0123456789abcdef"); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) { check(t, c.ready, nil, c.change) })
	}

	// Any play on the server, in every state.
	redirected := func(confirmed bool) func(r *rig) {
		return func(r *rig) {
			r.other.mediaBytes.Store(0)
			locked(r.other, func() { r.other.redirect = redirectAttempt{host: "x", confirmed: confirmed} })
		}
	}
	converted := func(kind core.DecisionKind) func(r *rig) {
		return func(r *rig) {
			r.output = &spareOutput{seek: r.h.clock.Now().Add(-time.Hour)}
			locked(r.other, func() { r.other.decision, r.other.encodedOutput = kind, true })
		}
	}
	kinds := map[string]struct {
		make func(r *rig)
		well bool // when nothing is wrong
	}{
		"direct": {func(*rig) {}, true},
		"direct, through Ether after a try at the service": {func(r *rig) {
			locked(r.other, func() { r.other.redirect = redirectAttempt{host: "x", relay: true} })
		}, true},
		"remux":                          {converted(core.DecisionRemux), true},
		"transcode":                      {converted(core.DecisionTranscode), true},
		"at the service":                 {redirected(true), false},
		"on its way to the service":      {redirected(false), false},
		"at the service with some bytes": {func(r *rig) { redirected(true)(r); r.other.mediaBytes.Store(1) }, false},
		"prepared only": {func(r *rig) {
			r.other.mediaBytes.Store(0)
			locked(r.other, func() { r.other.preparedOnly, r.other.viewerState, r.other.viewing.watched = true, "", 0 })
		}, false},
		"a version switch":               {func(r *rig) { locked(r.other, func() { r.other.switchFrom = "x" }) }, false},
		"a conversion nobody can follow": {func(r *rig) { locked(r.other, func() { r.other.decision = core.DecisionTranscode }) }, false},
		"without reports": {func(r *rig) {
			locked(r.other, func() { r.other.viewerState, r.other.viewerAt, r.other.viewing.watched = "", time.Time{}, 0 })
		}, false},
	}
	states := map[string]struct {
		change func(r *rig)
		well   bool
	}{
		"plays on":             {func(*rig) {}, true},
		"is paused":            {func(r *rig) { locked(r.other, func() { r.other.viewerState = "paused" }) }, true},
		"stalled long ago":     {func(r *rig) { locked(r.other, func() { r.other.cur.stallTimes[2] = r.h.clock.Now().Add(-spareAfter) }) }, true},
		"has a read under way": {func(r *rig) { r.other.current().reads.begin(r.h.clock.Now().Add(-time.Second)) }, true},
		"skipped long ago": {func(r *rig) {
			r.other.noteSpeedSeek(r.h.clock.Now().Add(-r.h.m.opts.SpeedGrace), r.h.m.opts.SpeedGrace)
		}, true},
		"has just begun": {func(r *rig) { locked(r.other, func() { r.other.viewing.watched = spareWatched - time.Second }) }, false},
		"went silent": {func(r *rig) {
			locked(r.other, func() { r.other.viewerAt = r.h.clock.Now().Add(-viewerReportGap - time.Second) })
		}, false},
		"has got nothing yet": {func(r *rig) { r.other.mediaBytes.Store(0) }, false},
		"buffers":             {func(r *rig) { locked(r.other, func() { r.other.viewerState = "buffering" }) }, false},
		"buffers, seen by us": {func(r *rig) { locked(r.other, func() { r.other.exp.bufferingSince = r.h.clock.Now() }) }, false},
		"stands still":        {func(r *rig) { locked(r.other, func() { r.other.exp.stalled = true }) }, false},
		"stalled lately": {func(r *rig) {
			locked(r.other, func() { r.other.cur.stallTimes[2] = r.h.clock.Now().Add(-spareAfter + time.Second) })
		}, false},
		"has a slow connection":  {func(r *rig) { locked(r.other, func() { r.other.clientLinkStallAt = r.h.clock.Now() }) }, false},
		"waits for a read":       {func(r *rig) { r.other.current().reads.begin(r.h.clock.Now().Add(-spareBlocked)) }, false},
		"has a read given up":    {func(r *rig) { r.other.current().deadRead.Store(&sourceRead{}) }, false},
		"tries that read again":  {func(r *rig) { r.other.current().deadReadAttempt.Store(&sourceRead{}) }, false},
		"tries a range again":    {func(r *rig) { r.other.current().retryPending = true }, false},
		"looks for another file": {func(r *rig) { r.other.current().backgroundFailover.Store(true) }, false},
		"changes the file":       {func(r *rig) { r.other.failingOver.Store(true) }, false},
		"changes to a remux":     {func(r *rig) { r.other.directBitrateRestart.Store(true) }, false},
		"is being decided":       {func(r *rig) { r.other.decisionPending.Store(true) }, false},
		"has a new source":       {func(r *rig) { r.other.resetSpeed(r.h.clock.Now(), time.Second) }, false},
		"fills up after a skip":  {func(r *rig) { locked(r.other, func() { r.other.directFillUntil = r.h.clock.Now().Add(time.Second) }) }, false},
		"is slow":                {func(r *rig) { speed(r.other, func() { r.other.slowChecks = 1 }) }, false},
		"was blocked":            {func(r *rig) { speed(r.other, func() { r.other.slowBlockedSince = r.h.clock.Now() }) }, false},
		"is slow, not adaptable": {func(r *rig) { speed(r.other, func() { r.other.deliverySlowChecks.slowChecks = 1 }) }, false},
		"was blocked, not adaptable": {func(r *rig) {
			speed(r.other, func() { r.other.deliverySlowChecks.slowBlockedSince = r.h.clock.Now() })
		}, false},
		"has a slow encoder": {func(r *rig) { speed(r.other, func() { r.other.encoderSlowChecks = 1 }) }, false},
		"skipped": {func(r *rig) {
			if r.output != nil { // the next look at its speed has yet to come
				r.output.seek = r.h.clock.Now().Add(-r.h.m.opts.SpeedGrace + time.Second)
				return
			}
			r.other.noteReadPos(1000, 10, r.h.clock.Now(), time.Minute)
			r.other.noteReadPos(9000, 10, r.h.clock.Now(), time.Minute)
		}, false},
		"skipped, by its reports": {func(r *rig) {
			locked(r.other, func() { r.other.exp.loadAt = r.h.clock.Now() })
		}, false},
	}
	for kind, k := range kinds {
		for state, c := range states {
			t.Run(kind+", "+state, func(t *testing.T) { check(t, k.well && c.well, k.make, c.change) })
		}
		for state, end := range map[string]func(r *rig){
			"has ended":          func(r *rig) { r.other.stopAt = r.h.clock.Now() },
			"was closed":         func(r *rig) { r.other.closed = true },
			"was stopped by app": func(r *rig) { r.other.stoppedBySurface = true },
			"was let go":         func(r *rig) { r.other.awayReleased = true },
		} {
			t.Run(kind+", "+state, func(t *testing.T) {
				check(t, true, k.make, func(r *rig) { locked(r.other, func() { r.other.exp.stalled = true; end(r) }) })
			})
		}
	}
	t.Run("a skip whose first read waits", func(t *testing.T) {
		check(t, false, nil, func(r *rig) {
			r.other.noteReadPos(1000, 10, r.h.clock.Now().Add(-time.Hour), time.Second)
			r.other.current().reads.beginRange(r.h.clock.Now().Add(-time.Second), 9000, 10, nil)
		})
	})
	t.Run("the next read", func(t *testing.T) {
		check(t, true, nil, func(r *rig) {
			r.other.noteReadPos(1000, 10, r.h.clock.Now().Add(-time.Hour), time.Second)
			r.other.current().reads.beginRange(r.h.clock.Now().Add(-time.Second), 1010, 10, nil)
		})
	})
	t.Run("a title without such reads", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"})
		if h.m.SpareReadReady(h.m.InputURL(h.prepare(owner, movieKey, "one").ID)) || h.m.SpareReadReady("http://127.0.0.1/src/a/b") {
			t.Error("ready")
		}
	})
}

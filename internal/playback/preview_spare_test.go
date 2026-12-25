package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type spareSource struct {
	controlledDeliverySource
	service string
	busy    bool
}

// unmeasuredSource is one that does not say what it brings.
type unmeasuredSource struct {
	core.MediaSource
	service string
}

func (s *unmeasuredSource) SpareService() string                                { return s.service }
func (*unmeasuredSource) SpareReady() (now, ever bool)                          { return true, true }
func (*unmeasuredSource) ReadSpareContext(context.Context, []byte, int64) error { return nil }

// spareReadSource is a title of the service that says how each spare read ends.
type spareReadSource struct {
	*heldReadSource
	spared []mp4Range
	answer func(ctx context.Context) error
	look   func() // when somebody asks what it has brought
}

func (*spareReadSource) SpareService() string         { return "service" }
func (*spareReadSource) SpareReady() (now, ever bool) { return true, true }
func (s *spareReadSource) SourceDelivery() core.SourceDelivery {
	if s.look != nil {
		s.look()
	}
	return core.SourceDelivery{Bytes: 1 << 30, Busy: time.Second}
}
func (s *spareReadSource) ReadSpareContext(ctx context.Context, p []byte, off int64) error {
	s.mu.Lock()
	s.spared = append(s.spared, mp4Range{off, off + int64(len(p))})
	answer := s.answer
	s.mu.Unlock()
	if answer != nil {
		if err := answer(ctx); err != nil {
			return err
		}
	}
	if s.damaged != nil {
		_, err := s.damaged.ReadAt(p, off)
		return err
	}
	_, err := s.previewReadSource.ReadAt(p, off)
	return err
}

func (s *spareReadSource) takeSpared() []mp4Range {
	s.mu.Lock()
	defer s.mu.Unlock()
	spared := s.spared
	s.spared = nil
	return spared
}

// watched makes the only play one that needs nothing now.
func watched(h *harness, input string) *session {
	s := h.m.generationFor(input).sess
	h.clock.Advance(time.Hour)
	s.recordDelivery(core.SourceDelivery{}, h.clock.Now())
	h.clock.Advance(spareSpeedSpan)
	s.touchTimeline(h.clock.Now()) // the manager ends plays that nobody has touched for long
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mediaBytes.Store(1)
	s.decision = core.DecisionDirectPlay
	s.viewerState, s.viewerAt, s.viewing.watched = "playing", h.clock.Now(), spareWatched
	return s
}

func (s *spareSource) SpareService() string                                { return s.service }
func (s *spareSource) SpareReady() (now, ever bool)                        { return !s.busy, true }
func (*spareSource) ReadSpareContext(context.Context, []byte, int64) error { return nil }

// spareOutput is the output of an encoder that somebody watches.
type spareOutput struct {
	core.HLSSession
	seek time.Time
}

func (o *spareOutput) RecoveryBuffer() core.RecoveryBuffer {
	return core.RecoveryBuffer{SeekAt: o.seek}
}

// httpOutput is one that does not say how far it is.
type httpOutput struct {
	core.HLSSession
	of *spareOutput
}

func (o httpOutput) SeekAt() time.Time { return o.of.seek }

// A preview of a part nobody has watched may ask the service only while every
// play from there is well and the film's source has time to spare.
func TestSpareReadReady(t *testing.T) {
	const film = 800_000 // bytes a second
	type rig struct {
		h         *harness
		s, other  *session // s has the film
		g         *generation
		src, from *spareSource // of the other one
		output    *spareOutput // of the other play, if it is converted
		http      bool         // which leaves in one piece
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
	// idle has the source bring the film and then asks for nothing any more.
	idle := func(r *rig, times float64) {
		deliver(r, times)
		speed(r.s, func() { r.s.delivery = deliveryTracker{} })
		r.s.recordDelivery(r.src.SourceDelivery(), r.h.clock.Now().Add(-spareSpeedSpan))
	}
	mute := func(r *rig) { locked(r.s, func() { r.s.viewerState, r.s.viewerAt = "", time.Time{} }) }
	check := func(t *testing.T, want bool, kind, change func(r *rig)) {
		t.Parallel()
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second)}, []string{"A"}, func(h *harness, o *Options) { o.SpeedCheckInterval = time.Hour })
		r := &rig{h: h, s: h.m.lookup(h.prepare(owner, movieKey, "one").ID), other: h.m.lookup(h.prepare(owner, movieKey, "two").ID)}
		h.m.deps.HLSLookup = func(id string) (core.HLSSession, bool) {
			if r.output == nil || id != r.other.id {
				return nil, false
			}
			if r.http {
				return httpOutput{r.output.HLSSession, r.output}, true
			}
			return r.output, true
		}
		r.g = r.s.current()
		r.src = &spareSource{controlledDeliverySource: controlledDeliverySource{MediaSource: r.g.src}, service: "service"}
		r.from = &spareSource{controlledDeliverySource: controlledDeliverySource{MediaSource: r.other.current().src}, service: "service"}
		for _, s := range []*session{r.s, r.other} {
			select {
			case <-s.current().indexReady:
			case <-time.After(10 * time.Second):
				t.Fatal("index fill never finished")
			}
		}
		r.g.src, r.other.cur.src = r.src, r.from
		h.clock.Advance(time.Hour)
		r.s.recordDelivery(core.SourceDelivery{}, h.clock.Now())
		r.other.recordDelivery(core.SourceDelivery{}, h.clock.Now())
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
		samples := func() (one, two deliveryTracker) {
			speed(r.s, func() { one = r.s.delivery })
			speed(r.other, func() { two = r.other.delivery })
			return one, two
		}
		one, two := samples()
		if got, ever := h.m.SpareReadReady(h.m.InputURL(r.s.id)); got != want || !ever {
			t.Errorf("ready: %v, want %v; ever: %v", got, want, ever)
		}
		if a, b := samples(); a != one || b != two {
			t.Error("the question changed what the plays have measured")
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
		"a film that has read nothing from its source": {func(r *rig) { r.src.set(core.SourceDelivery{}) }, false},
		"a film that has all it needs for now":         {func(r *rig) { idle(r, 3) }, true},
		"the same from a slow source":                  {func(r *rig) { idle(r, 1.1) }, false},
		"a source measured for a short time": {func(r *rig) {
			speed(r.s, func() { r.s.delivery = deliveryTracker{} })
			r.s.recordDelivery(core.SourceDelivery{}, r.h.clock.Now().Add(-spareSpeedSpan+time.Second))
		}, false},
		"a source that is silent":   {func(r *rig) { r.src.set(core.SourceDelivery{InFlight: 1, Busy: 10 * time.Second}) }, false},
		"no rate yet":               {func(r *rig) { r.s.resetSpeed(r.h.clock.Now().Add(-time.Hour), time.Second) }, false},
		"a source that has no time": {func(r *rig) { r.src.busy = true }, false},
		"a paused film":             {func(r *rig) { locked(r.s, func() { r.s.viewerState = "paused" }) }, false},
		"a film paused long ago":    {func(r *rig) { locked(r.s, func() { r.s.viewerState, r.s.viewerAt = "paused", time.Time{} }) }, false},
		"a player that has gone without a word": {func(r *rig) {
			locked(r.s, func() { r.s.viewerAt = r.h.clock.Now().Add(-viewerReportGap - time.Second) })
		}, false},
		"a player that reports no place": {func(r *rig) {
			locked(r.s, func() { r.s.viewerAt, r.s.lastProgressAt = time.Time{}, r.h.clock.Now() })
		}, true},
		"a player without reports that reads": {func(r *rig) { mute(r); r.s.activeReads.Add(1) }, true},
		"one that has read a moment ago":      {func(r *rig) { mute(r); r.s.lastMediaAt = r.h.clock.Now().Add(-viewerReportGap) }, true},
		"one that reads no more": {func(r *rig) {
			mute(r)
			r.s.lastMediaAt = r.h.clock.Now().Add(-viewerReportGap - time.Second)
		}, false},
		"one that reads from a slow source": {func(r *rig) { mute(r); r.s.activeReads.Add(1); deliver(r, 1.1) }, false},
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
		"another file being tried out": {func(r *rig) {
			r.h.m.mu.Lock()
			defer r.h.m.mu.Unlock()
			r.h.m.standbyActive++
		}, false},
		"somebody who watches Live TV": {func(r *rig) {
			if err := r.h.m.BeginChannel(owner, core.ClientCaps{ClientID: "tv"}, "live-0123456789abcdef"); err != nil {
				t.Error(err)
			}
		}, true},
	} {
		t.Run(name, func(t *testing.T) { check(t, c.ready, nil, c.change) })
	}

	// Another play from the service, in every state.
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
		"remux":                            {converted(core.DecisionRemux), true},
		"transcode":                        {converted(core.DecisionTranscode), true},
		"remux in one piece":               {func(r *rig) { converted(core.DecisionRemux)(r); r.http = true }, true},
		"transcode in one piece":           {func(r *rig) { converted(core.DecisionTranscode)(r); r.http = true }, true},
		"at the service":                   {redirected(true), false},
		"on its way to the service":        {redirected(false), false},
		"on its way there with some bytes": {func(r *rig) { redirected(false)(r); r.other.mediaBytes.Store(1) }, false},
		"at the service with some bytes":   {func(r *rig) { redirected(true)(r); r.other.mediaBytes.Store(1) }, false},
		"a version switch":                 {func(r *rig) { locked(r.other, func() { r.other.switchFrom = "x" }) }, false},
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
		"has just begun":      {func(r *rig) { locked(r.other, func() { r.other.viewing.watched = spareWatched - time.Second }) }, false},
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
		"needs a remux":          {func(r *rig) { locked(r.other, func() { r.other.requiresRemux = true }) }, false},
		"has lost its source":    {func(r *rig) { locked(r.other, func() { r.other.inputFailureReason = "x" }) }, false},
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
		t.Run(kind+", from another service", func(t *testing.T) {
			check(t, true, k.make, func(r *rig) {
				r.from.service = "other"
				locked(r.other, func() { r.other.exp.stalled = true })
			})
		})
		t.Run(kind+", from no such service", func(t *testing.T) {
			check(t, true, k.make, func(r *rig) {
				locked(r.other, func() { r.other.exp.stalled, r.other.cur.src = true, r.from.MediaSource })
			})
		})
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
	// A paused play is not measured. What its source brought before counts then.
	for times, well := range map[float64]bool{3: true, 1.1: false} {
		t.Run(fmt.Sprintf("a play that was paused long ago, its source %v times as fast", times), func(t *testing.T) {
			check(t, well, nil, func(r *rig) {
				r.from.set(core.SourceDelivery{Bytes: int64(100 * times * film), Fetches: 20, Busy: 100 * time.Second})
				locked(r.other, func() { r.other.viewerState, r.other.viewerAt = "paused", r.h.clock.Now().Add(-time.Minute) })
				speed(r.other, func() { r.other.delivery = deliveryTracker{} })
				r.other.recordDelivery(core.SourceDelivery{}, r.h.clock.Now().Add(-time.Minute))
			})
		})
	}
	t.Run("a source that has begun anew", func(t *testing.T) {
		check(t, false, nil, func(r *rig) {
			speed(r.s, func() { r.s.delivery = deliveryTracker{} })
			r.s.recordDelivery(core.SourceDelivery{Bytes: 1 << 50, Fetches: 99, Busy: time.Hour}, r.h.clock.Now().Add(-spareSpeedSpan))
		})
	})
	for state, well := range map[string]bool{"paused": true, "playing": false} {
		t.Run("a conversion without an encoder, "+state, func(t *testing.T) {
			check(t, well, nil, func(r *rig) {
				locked(r.other, func() { r.other.decision, r.other.viewerState = core.DecisionTranscode, state })
			})
		})
	}
	// A player that says nothing is judged by its reads.
	for name, c := range map[string]struct {
		change func(r *rig)
		ready  bool
	}{
		"whose film is all here": {func(*rig) {}, true},
		"and a fast source":      {func(r *rig) { r.from.set(core.SourceDelivery{Bytes: 13 * film, Fetches: 2, Busy: 10 * time.Second}) }, true},
		"and a slow source":      {func(r *rig) { r.from.set(core.SourceDelivery{Bytes: 11 * film, Fetches: 2, Busy: 10 * time.Second}) }, false},
		"and a read under way":   {func(r *rig) { r.other.cur.reads.begin(r.h.clock.Now().Add(-time.Second)) }, true},
		"and a read that waits":  {func(r *rig) { r.other.cur.reads.begin(r.h.clock.Now().Add(-spareBlocked)) }, false},
		"that has just begun":    {func(r *rig) { r.other.startedAt = r.h.clock.Now().Add(-spareWatched + time.Second) }, false},
		"that has got nothing":   {func(r *rig) { r.other.mediaBytes.Store(0) }, false},
		"that went silent": {func(r *rig) {
			r.other.viewerState, r.other.viewerAt = "playing", r.h.clock.Now().Add(-viewerReportGap-time.Second)
		}, true},
		"and a source that does not say how fast it is": {func(r *rig) { r.other.cur.src = &unmeasuredSource{r.from.MediaSource, "service"} }, true},
		"and such a source that lets it wait": {func(r *rig) {
			r.other.cur.src = &unmeasuredSource{r.from.MediaSource, "service"}
			r.other.cur.reads.begin(r.h.clock.Now().Add(-spareBlocked))
		}, false},
	} {
		t.Run("a player without reports "+name, func(t *testing.T) {
			check(t, c.ready, func(r *rig) {
				locked(r.other, func() { r.other.viewerState, r.other.viewerAt, r.other.viewing.watched = "", time.Time{}, 0 })
			}, func(r *rig) { locked(r.other, func() { c.change(r) }) })
		})
	}
	// A title that is only prepared is no play until somebody asks for it.
	for name, c := range map[string]struct {
		change func(r *rig)
		ready  bool
	}{
		"and reads nothing":       {func(*rig) {}, true},
		"and looks for its index": {func(r *rig) { r.other.cur.indexReady = make(chan struct{}) }, false},
		"and warms its beginning": {func(r *rig) { r.other.warm.active = true }, false},
		"and reads":               {func(r *rig) { r.other.cur.reads.begin(r.h.clock.Now()) }, false},
		"and reads in background": {func(r *rig) { r.other.cur.backgroundRequests.Add(1) }, false},
		"and its source reads":    {func(r *rig) { r.from.set(core.SourceDelivery{InFlight: 1}) }, false},
		"with a read open":        {func(r *rig) { r.other.activeReads.Add(1) }, false},
		"with its first request":  {func(r *rig) { r.other.firstMediaRequestSeen = true }, false},
		"with a read done":        {func(r *rig) { r.other.mediaBytes.Store(1) }, false},
		"with a report":           {func(r *rig) { r.other.viewerState = "buffering" }, false},
		"for a play that goes on": {func(r *rig) { r.other.switchFrom = "x" }, false},
		"while it is decided":     {func(r *rig) { r.other.decisionPending.Store(true) }, false},
	} {
		t.Run("prepared only, "+name, func(t *testing.T) {
			check(t, c.ready, func(r *rig) {
				r.other.mediaBytes.Store(0)
				locked(r.other, func() {
					r.other.preparedOnly, r.other.viewerState, r.other.viewerAt, r.other.viewing.watched = true, "", time.Time{}, 0
				})
			}, func(r *rig) { locked(r.other, func() { c.change(r) }) })
		})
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
		input := h.m.InputURL(h.prepare(owner, movieKey, "one").ID)
		for _, input := range []string{input, "http://127.0.0.1/src/a/b"} {
			if now, ever := h.m.SpareReadReady(input); now || ever {
				t.Errorf("%v now, %v ever", now, ever)
			}
		}
		g := h.m.generationFor(input)
		g.src = &unmeasuredSource{g.src, "service"}
		if now, ever := h.m.SpareReadReady(input); now || ever {
			t.Errorf("a source that does not say what it brings: %v now, %v ever", now, ever)
		}
	})
}

// The frames of parts nobody has watched come with spare reads alone, one for
// each and one for the setup, and show what somebody gets who asks.
func TestWholeFilmPreviews(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	x264 := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0"}
	for _, c := range []struct {
		name, file string
		args       []string
		setup      int // most requests for it
	}{
		{"Matroska", "a.mkv", nil, 1},
		{"MP4", "a.mp4", []string{"-movflags", "+faststart"}, 0},
		{"MP4 in fragments", "a.mp4", []string{"-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "2000000"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := previewFixture(t, ffmpeg, c.file, slices.Concat(x264, c.args)...)
			if !strings.HasSuffix(c.file, ".mp4") {
				file = rearrangeMatroska(t, file, 0, false)
			}
			var src *spareReadSource
			h, _, info, input := playPreviewFixture(t, ffmpeg, file, 0, func(s *previewReadSource) core.MediaSource {
				src = &spareReadSource{heldReadSource: &heldReadSource{previewReadSource: s}}
				return src
			})
			h.m.sparePace.gap = 0
			watched(h, input)
			src.take()
			through := make(chan struct{}, 1)
			options := transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, Logger: slog.New(slog.DiscardHandler),
				PreviewInput: h.m.PreviewInput, IndexedPreviewInput: h.m.IndexedPreviewInput,
				Ahead: transcode.PreviewAhead{WholeFilm: 2 * time.Second, SpareReady: h.m.SpareReadReady, SpareInput: h.m.SparePreviewInput,
					MayWork: func(*core.StreamInfo) bool { return true },
					Idle: func() {
						select {
						case through <- struct{}{}:
						default:
						}
					}}}
			thumbs := transcode.NewThumbnails(options)
			thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: "ahead", InputURL: input, Info: info})
			select {
			case <-through:
			case <-time.After(5 * time.Minute):
				t.Fatal("the worker does not come to an end")
			}
			_ = thumbs.Close()
			got, ok := thumbs.TrickplaySheetSnapshot("ahead", info.Duration, 0, previewTestSlots)
			if !ok || got.Fallback {
				t.Fatalf("the worker ends without all frames, after requests %v", src.takeSpared())
			}
			if asked := src.take(); len(asked) != 0 {
				t.Errorf("reads of the kind a play makes: %v", asked)
			}
			if spared := src.takeSpared(); len(spared) < previewTestSlots || len(spared) > previewTestSlots+c.setup {
				t.Errorf("%d requests for %d frames: %v", len(spared), previewTestSlots, spared)
			}
			asked := transcode.NewThumbnails(options)
			defer asked.Close()
			for slot, want := range previewCells(t, asked, "asked", input, info, false) {
				if len(want) == 0 || !bytes.Equal(got.Cells[slot], want) {
					t.Errorf("slot %d is another picture than somebody gets who asks", slot)
				}
			}
		})
	}
}

// What SparePreviewInput says about a read decides whether it is tried again.
func TestSparePreviewInput(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := rearrangeMatroska(t, previewFixture(t, ffmpeg, "a.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0"), 0, false)
	open := func(t *testing.T) (*harness, *spareReadSource, *session, core.MediaInfo, string) {
		var src *spareReadSource
		h, _, info, input := playPreviewFixture(t, ffmpeg, file, 0, func(s *previewReadSource) core.MediaSource {
			src = &spareReadSource{heldReadSource: &heldReadSource{previewReadSource: s}}
			return src
		})
		h.m.sparePace.gap = 0
		return h, src, watched(h, input), info, input
	}
	refused := errors.New("refused")
	pause := func(s *session) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.viewerState = "paused"
	}
	for _, c := range []struct {
		name   string
		change func(*harness, *spareReadSource, *session)
		asked  bool
		err    error
	}{
		{"served", func(*harness, *spareReadSource, *session) {}, true, nil},
		{"refused", func(_ *harness, src *spareReadSource, _ *session) {
			src.answer = func(context.Context) error { return refused }
		}, true, refused},
		{"no connection left", func(_ *harness, src *spareReadSource, _ *session) {
			src.answer = func(context.Context) error { return core.ErrNotAvailable }
		}, false, context.Canceled},
		{"a pause before the read", func(_ *harness, _ *spareReadSource, s *session) { pause(s) }, false, context.Canceled},
		{"a pause during the read", func(_ *harness, src *spareReadSource, s *session) {
			src.answer = func(ctx context.Context) error {
				pause(s)
				<-ctx.Done()
				return ctx.Err()
			}
		}, true, context.Canceled},
		{"a title without frames of its own", func(h *harness, _ *spareReadSource, s *session) {
			s.cur.preview.noteOdd()
			s.cur.preview.noteOdd()
		}, false, core.ErrNotAvailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, src, s, _, input := open(t)
			c.change(h, src, s)
			_, done, asked, err := h.m.SparePreviewInput(t.Context(), input, 4*time.Second)
			if asked && h.m.sparePace.last.IsZero() {
				t.Error("the next request need not wait")
			}
			if asked != c.asked || !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
				t.Errorf("asked %v, %v; want %v, %v", asked, err, c.asked, c.err)
			}
			if err == nil {
				done()
			}
			if n := len(src.takeSpared()); n > 2 || c.asked && n == 0 {
				t.Errorf("%d requests", n)
			}
		})
	}

	t.Run("lets go of the source when nobody looks at it any more", func(t *testing.T) {
		h, src, _, _, input := open(t)
		var reading, looking atomic.Bool
		looked := make(chan struct{}, 1)
		src.look = func() {
			if !reading.Load() {
				return
			}
			looking.Store(true)
			defer looking.Store(false)
			select {
			case looked <- struct{}{}:
			default:
			}
			time.Sleep(50 * time.Millisecond)
		}
		src.answer = func(context.Context) error {
			reading.Store(true)
			<-looked
			return refused
		}
		if _, _, _, err := h.m.SparePreviewInput(t.Context(), input, 4*time.Second); !errors.Is(err, refused) {
			t.Fatal(err)
		}
		if looking.Load() {
			t.Error("it is still looked at")
		}
	})

	t.Run("a layout nobody knows", func(t *testing.T) {
		h, src, _, info, input := open(t)
		src.damaged = bytes.NewReader(make([]byte, len(file)))
		for n := range 4 {
			_, _, asked, err := h.m.SparePreviewInput(t.Context(), input, info.Keyframes[n].Time)
			if err == nil || asked != (n < previewSpanTries) {
				t.Errorf("try %d: asked %v, %v", n+1, asked, err)
			}
		}
	})

	t.Run("what is here is not asked for", func(t *testing.T) {
		h, src, _, info, input := open(t)
		src.set([]mp4Range{{0, info.Keyframes[2].Offset}}, nil)
		_, done, asked, err := h.m.SparePreviewInput(t.Context(), input, 4*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		done()
		spared := src.takeSpared()
		if !asked || len(spared) != 1 || spared[0].start != info.Keyframes[2].Offset {
			t.Errorf("requests %v", spared)
		}
	})

	t.Run("a frame longer than thought", func(t *testing.T) {
		h, src, s, info, input := open(t)
		for range previewSpanSettled {
			s.cur.preview.note(64)
		}
		_, done, _, err := h.m.SparePreviewInput(t.Context(), input, 4*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		done()
		frame := slices.DeleteFunc(src.takeSpared(), func(r mp4Range) bool { return r.start < info.Keyframes[0].Offset })
		if len(frame) != 2 || frame[1].start != frame[0].end {
			t.Errorf("requests %v, want one more for the rest", frame)
		}
	})
}

func TestSparePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := sparePace{gap: spareGap}
		began := time.Now()
		for range 13 {
			if err := p.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			p.began()
		}
		if took := time.Since(began); took != time.Minute {
			t.Errorf("13 requests in %s, want a minute", took)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := p.wait(ctx); err == nil || time.Since(began) != time.Minute+time.Second {
			t.Errorf("does not end with its context: %v", err)
		}
	})
}

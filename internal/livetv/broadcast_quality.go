package livetv

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A library channel is sent in a few shared pictures, never one for each limit.
// Everyone without a tighter limit shares the full picture; the rest share a
// smaller one that fits. Each running picture has one encoder, and keeps its
// size, frame rate and codec for as long as it runs.
//
// An encoder can lower its bitrate in place, under the one slot it holds, when
// the server is busy or when a viewer with a limit has no encoder to use. It
// goes back up afterwards, never above what it started with.

// pictureStep is one shared picture. kbps includes sound.
type pictureStep struct {
	height, kbps int
	optional     bool // may be refused or taken back
	faster       bool // less work for a processor, at some quality
}

func (s pictureStep) within(limit pictureStep) bool {
	return s.height <= limit.height && (limit.kbps <= 0 || s.kbps <= limit.kbps)
}

func (s pictureStep) same(o pictureStep) bool { return s.height == o.height && s.kbps == o.kbps }

// pictureLadder is every picture one channel can send.
type pictureLadder struct {
	full    pictureStep
	busy    pictureStep   // full while the server cannot keep up with it
	smaller []pictureStep // for tighter limits, best first; at most two run
}

const (
	smallestKbps     = 500
	smallerStepLimit = 2
	fullShareKbps    = 3000 // the lowest limit the full picture is lowered to
)

func (p libraryPicture) ladder() pictureLadder {
	full := pictureStep{height: p.height, kbps: p.kbps, optional: p.upgraded}
	l := pictureLadder{full: full, busy: pictureStep{height: p.height, kbps: max(2000, p.kbps*5/8), faster: true}}
	if full.height > 1080 {
		l.smaller = append(l.smaller, pictureStep{height: 1080, kbps: 8000}, pictureStep{height: 1080, kbps: 6000})
	}
	for _, s := range []pictureStep{{height: 720, kbps: 5000}, {height: 720, kbps: 3000}, {height: 720, kbps: 2000}, {height: 480, kbps: 1000}} {
		if s.height <= full.height && s.kbps < full.kbps {
			l.smaller = append(l.smaller, s)
		}
	}
	return l
}

// step is the picture a viewer shares: the best that fits their limits.
func (l pictureLadder) step(caps core.ClientCaps) pictureStep {
	for _, s := range append([]pictureStep{l.full}, l.smaller...) {
		if (caps.MaxHeight <= 0 || s.height <= caps.MaxHeight) && (caps.MaxBitrateKbps <= 0 || s.kbps <= caps.MaxBitrateKbps) {
			return s
		}
	}
	least := pictureStep{height: 480, kbps: 1000}
	if caps.MaxBitrateKbps > 0 && caps.MaxBitrateKbps < least.kbps {
		least.kbps = min(smallestKbps, caps.MaxBitrateKbps)
	}
	return least
}

type retuner interface {
	Retune(to, from transcode.RetuneStep) <-chan transcode.RetuneResult
}

type channelReserver interface {
	ReserveChannelWork(transcode.ChannelWork) (*transcode.ChannelGrant, error)
}

func (b *broadcast) channelWork(step pictureStep) transcode.ChannelWork {
	kind := transcode.ChannelWorkBaseline
	if step.optional {
		kind = transcode.ChannelWorkOptional
	}
	return transcode.ChannelWork{Kind: kind, Codec: pictureCodec(step.height), Height: step.height, WorkingHeight: b.format.Height, FPSNum: b.format.FPSNum, FPSDen: b.format.FPSDen}
}

// stepChange is one requested step. done closes once it applied or failed.
type stepChange struct {
	target pictureStep
	done   chan struct{}
	err    error
}

func decisionStep(d core.Decision) pictureStep {
	return pictureStep{height: d.MaxHeight, kbps: d.BitrateKbps}
}

// headingLocked is the step r's next segments will be made at.
func (r *broadcastRendition) headingLocked() pictureStep {
	if r.change != nil {
		return r.change.target
	}
	return r.now
}

func (b *broadcast) shared() bool { return b.ladder.full.kbps > 0 }

// closestLocked is the best running picture a viewer of step may watch.
func (b *broadcast) closestLocked(step pictureStep, effects core.AudioEffects) *broadcastRendition {
	var best *broadcastRendition
	for _, r := range b.renditions {
		if h := r.headingLocked(); r.audioEffects == effects && h.within(step) && (best == nil || best.headingLocked().within(h)) {
			best = r
		}
	}
	return best
}

// makeRoomLocked finds a place for a viewer when no encoder is free: the closest
// running picture that fits, else a smaller picture lowered to their step, else
// the full one lowered to their limit. Sizes never change.
func (b *broadcast) makeRoomLocked(step pictureStep, effects core.AudioEffects, caps core.ClientCaps) *broadcastRendition {
	if r := b.closestLocked(step, effects); r != nil {
		return r
	}
	var small, full *broadcastRendition
	for _, r := range b.renditions {
		switch {
		case r.audioEffects != effects:
		case r.own.same(b.ladder.full):
			full = r
		case r.own.height <= step.height && (small == nil || r.headingLocked().within(small.headingLocked())):
			small = r
		}
	}
	if small != nil && b.requestStepLocked(small, pictureStep{height: small.own.height, kbps: step.kbps}) != nil {
		return small
	}
	if limit := caps.MaxBitrateKbps; full != nil && limit >= fullShareKbps && (caps.MaxHeight <= 0 || full.own.height <= caps.MaxHeight) &&
		b.requestStepLocked(full, pictureStep{height: full.own.height, kbps: limit}) != nil {
		return full
	}
	return nil
}

// mergeableLocked is a smaller picture whose viewers can watch another running
// one of the same size, so its encoder can make the full picture instead.
func (b *broadcast) mergeableLocked(effects core.AudioEffects) *broadcastRendition {
	for _, r := range b.renditions {
		for _, other := range b.renditions {
			if r != other && r.audioEffects == effects && other.audioEffects == effects && r.fixed == 0 &&
				!r.own.same(b.ladder.full) && other.own.height == r.own.height && other.headingLocked().kbps < r.now.kbps {
				return r
			}
		}
	}
	return nil
}

// smallerFullLocked reports that both places for smaller pictures are taken.
func (b *broadcast) smallerFullLocked() bool {
	n := 0
	for _, r := range b.renditions {
		if !r.own.same(b.ladder.full) {
			n++
		}
	}
	return n >= smallerStepLimit
}

// requestStepLocked asks r's encoder for another step at its next segment
// boundary. It returns nil when the encoder cannot change in place.
func (b *broadcast) requestStepLocked(r *broadcastRendition, target pictureStep) *stepChange {
	encoder, ok := r.encoder.(retuner)
	if !ok || target.height != r.now.height {
		return nil
	}
	if r.change != nil && r.change.target.same(target) {
		return r.change
	}
	step := func(s pictureStep) transcode.RetuneStep {
		return transcode.RetuneStep{BitrateKbps: s.kbps, Faster: s.faster, Work: b.channelWork(s)}
	}
	change := &stepChange{target: target, done: make(chan struct{})}
	r.change = change
	result := encoder.Retune(step(target), step(r.now))
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		out := <-result
		b.mu.Lock()
		change.err = out.Err
		if out.Err == nil {
			r.now, r.stepSeq, r.kbps = target, out.Seq, target.kbps
		}
		if r.change == change {
			r.change = nil
		}
		b.mu.Unlock()
		close(change.done)
		if !errors.Is(out.Err, transcode.ErrRetuneSuperseded) {
			b.logger.Info("channel bitrate changed", "rendition", r.id, "height", target.height, "bitrate_kbps", target.kbps, "segment", out.Seq, "err", out.Err)
		}
	}()
	return change
}

// lowerLocked takes the full picture to its busy step.
func (b *broadcast) lowerLocked(r *broadcastRendition) *stepChange {
	if r.busy || !r.own.same(b.ladder.full) {
		return nil
	}
	r.busy = true
	if r.now.within(b.ladder.busy) {
		return nil // already lower, for a viewer
	}
	return b.requestStepLocked(r, b.ladder.busy)
}

// pictureSample is one second's evidence of whether an encoder keeps up.
type pictureSample struct {
	speed     float64 // ffmpeg's average since it started; 0 unknown
	repeating bool    // the output repeats pictures because this encoder is behind
	backlog   int     // ticks waiting for the encoder
	seq       int64   // newest finished segment
	lag       time.Duration
	segment   time.Duration
	fps       int
}

const (
	pictureSlowAfter  = 5 * time.Second
	pictureSettle     = 10 * time.Second
	pictureReturn     = time.Minute
	pictureReturnMax  = 10 * time.Minute
	pictureRoomCheck  = 5 * time.Second // how soon a freed encoder is noticed
	pictureReturnFail = 2 * time.Minute // a step down this soon after a return makes it a failed one
)

// pictureHealth turns samples into step-down and return decisions.
type pictureHealth struct {
	slowSince, healthySince, settled, raised time.Time
	wait                                     time.Duration
	backlog, late                            int
	lateSeq                                  int64
}

func (h *pictureHealth) observe(now time.Time, s pictureSample) (down, up bool) {
	if h.wait == 0 {
		h.wait = pictureReturn
	}
	growing := s.backlog > h.backlog && s.backlog > s.fps/4
	h.backlog = s.backlog
	if s.seq != h.lateSeq {
		h.lateSeq = s.seq
		if s.segment > 0 && s.lag > s.segment/2 {
			h.late++
		} else {
			h.late = 0
		}
	}
	if now.Before(h.settled) {
		// The change itself holds up one segment.
		h.slowSince, h.late, h.healthySince = time.Time{}, 0, now
		return false, false
	}
	if s.repeating || s.speed > 0 && s.speed < 0.98 && growing {
		if h.slowSince.IsZero() {
			h.slowSince = now
		}
	} else {
		h.slowSince = time.Time{}
	}
	if !h.slowSince.IsZero() || h.late > 0 {
		h.healthySince = now
	}
	if h.healthySince.IsZero() {
		h.healthySince = now
	}
	if h.late >= 2 || !h.slowSince.IsZero() && now.Sub(h.slowSince) >= pictureSlowAfter {
		return true, false
	}
	return false, now.Sub(h.healthySince) >= h.wait
}

func (h *pictureHealth) lowered(now time.Time) {
	if !h.raised.IsZero() && now.Sub(h.raised) < pictureReturnFail {
		h.wait = min(2*max(h.wait, pictureReturn), pictureReturnMax)
	} else {
		h.wait = pictureReturn
	}
	h.raised = time.Time{}
	h.settle(now)
}

func (h *pictureHealth) returned(now time.Time) {
	h.raised = now
	h.settle(now)
}

// refused leaves the picture where it is and asks again after another wait.
func (h *pictureHealth) refused(now time.Time) { h.healthySince = now }

func (h *pictureHealth) settle(now time.Time) {
	h.settled, h.slowSince, h.late, h.healthySince = now.Add(pictureSettle), time.Time{}, 0, now
}

func (b *broadcast) samplePicture(r *broadcastRendition) pictureSample {
	s := pictureSample{segment: b.segment, fps: b.format.FPSNum / max(1, b.format.FPSDen)}
	s.repeating, s.backlog = r.queue.pressure()
	if source, ok := r.encoder.(interface{ RealtimeSpeed() float64 }); ok {
		s.speed = source.RealtimeSpeed()
	}
	if source, ok := r.encoder.Segments().(interface {
		NewestLag() (int64, time.Duration)
	}); ok {
		s.seq, s.lag = source.NewestLag()
	}
	return s
}

func (q *broadcastFrameQueue) pressure() (repeating bool, backlog int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.repeating, len(q.frames) - q.head
}

// watchPicture lowers one encoder and raises it again for its lifetime.
func (b *broadcast) watchPicture(ctx context.Context, r *broadcastRendition) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		b.mu.Lock()
		grant := r.grant
		b.mu.Unlock()
		var yielded <-chan struct{}
		if grant != nil {
			yielded = grant.Yielded()
		}
		var change *stepChange
		select {
		case <-ctx.Done():
			return
		case <-yielded:
			r.health.lowered(time.Now())
			b.mu.Lock()
			if change = b.lowerLocked(r); change == nil && r.change != nil {
				change = r.change
			}
			b.mu.Unlock()
			if change == nil {
				// It already runs lower than asked. Wait for its next change, which
				// re-arms the reservation, without spinning on this one.
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				continue
			}
		case <-tick.C:
			change = b.stepPicture(time.Now(), r, b.samplePicture(r))
		}
		if change == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-change.done:
			b.mu.Lock()
			failed := change.err != nil
			b.mu.Unlock()
			if failed {
				r.health.refused(time.Now())
			}
		}
	}
}

// stepPicture applies one sample and reports the change it asked for.
func (b *broadcast) stepPicture(now time.Time, r *broadcastRendition, sample pictureSample) *stepChange {
	down, up := r.health.observe(now, sample)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.renditions[r.id] != r || r.change != nil {
		return nil
	}
	if down {
		r.health.lowered(now)
		return b.lowerLocked(r)
	}
	if r.fixed > 0 || r.now.same(r.own) {
		return nil
	}
	// A viewer's limit no longer holds it: go back at once to what the server
	// allows. After load, only once it has kept up for a while.
	target := r.own
	if r.busy {
		if !up {
			if r.now.kbps >= b.ladder.busy.kbps {
				return nil
			}
			target = b.ladder.busy
		} else {
			r.health.returned(now)
		}
	} else if !r.health.steady(now) {
		return nil
	}
	change := b.requestStepLocked(r, target)
	if change == nil || !target.same(r.own) || !r.busy {
		return change
	}
	r.busy = false
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		<-change.done
		b.mu.Lock()
		defer b.mu.Unlock()
		if change.err != nil && !r.now.same(r.own) {
			r.busy = true
		}
	}()
	return change
}

// steady reports that nothing is wrong right now.
func (h *pictureHealth) steady(now time.Time) bool {
	return !now.Before(h.settled) && h.slowSince.IsZero() && h.late == 0
}

// awayPicture is a rendition viewers want while they watch a smaller one.
type awayPicture struct {
	decision core.Decision
	caps     core.ClientCaps
	viewers  int // leases elsewhere that would come back
	wait     time.Duration
	started  time.Time // the last return
	waiting  bool
}

// waitForLocked starts a rendition for viewers sharing another one, once there is
// an encoder for it.
func (b *broadcast) waitForLocked(id string, decision core.Decision, caps core.ClientCaps) {
	b.awayLocked(id, decision, caps, pictureRoomCheck)
	b.away[id].viewers++
}

func (b *broadcast) awayLocked(id string, decision core.Decision, caps core.ClientCaps, wait time.Duration) {
	if b.away == nil {
		b.away = map[string]*awayPicture{}
	}
	a := b.away[id]
	if a == nil {
		a = &awayPicture{decision: decision, caps: caps, wait: wait}
		b.away[id] = a
	} else if !a.started.IsZero() && time.Since(a.started) < pictureReturnFail {
		a.wait = min(2*max(a.wait, wait), pictureReturnMax)
	} else {
		a.wait = wait
	}
	if a.waiting || b.closed {
		return
	}
	a.waiting = true
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.returnPicture(id, a)
	}()
}

// returnPicture starts a rendition viewers are waiting for once the machine has
// room, without taking a slot from anyone. They follow by themselves.
func (b *broadcast) returnPicture(id string, a *awayPicture) {
	for {
		b.mu.Lock()
		wait := a.wait
		b.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-b.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		b.mu.Lock()
		done := b.closed || a.viewers == 0 || b.renditions[id] != nil
		full := len(b.renditions) >= broadcastRenditionLimit || !decisionStep(a.decision).same(b.ladder.full) && b.smallerFullLocked()
		if done {
			a.waiting = false
			b.mu.Unlock()
			return
		}
		b.mu.Unlock()
		if full {
			continue
		}
		b.startMu.Lock()
		r, err := b.startRendition(b.ctx, id, a.decision, a.caps, 0)
		b.startMu.Unlock()
		if err != nil {
			b.logger.Debug("channel picture could not return", "rendition", id, "reason", err)
			continue
		}
		b.mu.Lock()
		a.started = time.Now()
		b.mu.Unlock()
		b.logger.Info("channel picture returned", "rendition", id)
		// Viewers come over with their next request. Do not encode for nobody,
		// but try again for one who only paused.
		unclaimed := time.NewTimer(30 * time.Second)
		select {
		case <-b.ctx.Done():
			unclaimed.Stop()
			return
		case <-unclaimed.C:
		}
		b.mu.Lock()
		if b.renditions[id] == r {
			if r.viewers > 0 {
				a.waiting = false
				b.mu.Unlock()
				return
			}
			delete(b.renditions, id)
			b.noteRenditionSeqLocked(r)
			r.cancel()
		}
		a.wait = min(2*a.wait, pictureReturnMax)
		b.mu.Unlock()
	}
}

// awaitStep waits until a rendition a limited viewer shares has produced media
// within their limit, and returns the first such segment.
func (b *broadcast) awaitStep(ctx context.Context, r *broadcastRendition, limit pictureStep) (int64, error) {
	for {
		b.mu.Lock()
		change, now, seq := r.change, r.now, r.stepSeq
		gone := b.closed || b.renditions[r.id] != r
		b.mu.Unlock()
		if gone || change == nil && !now.within(limit) {
			return 0, fmt.Errorf("channel picture did not step down: %w", errBroadcastRetired)
		}
		if change == nil {
			index := r.encoder.Segments()
			for {
				latest, ok := index.Latest()
				if ok && latest.Seq >= seq {
					return seq, nil
				}
				after := int64(-1)
				if ok {
					after = latest.Seq
				}
				if _, err := index.Wait(ctx, after); err != nil {
					return 0, err
				}
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-change.done:
		}
	}
}

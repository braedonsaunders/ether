package stream

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	throughputSample   = time.Second
	throughputLow      = 9 * time.Second
	predictiveRunway   = 4 * time.Second
	throughputRecovery = 40 * time.Second
	criticalRunway     = 2 * time.Second
)

type playbackThroughput struct {
	mu        sync.Mutex
	borrowing atomic.Bool // read by the existing concurrency governor

	cursor *cursor
	demand core.UsenetPlaybackDemand
	epoch  uint64

	at         time.Time
	delivery   core.SourceDelivery
	buffer     int64
	rate       float64
	need       float64
	lowSince   time.Time
	lowBuffer  int64
	goodSince  time.Time
	trialSince time.Time

	active  bool
	first   time.Time
	primary string
	backups map[string]struct{}

	tier core.UsenetAssistTier
}

func (s *source) observeThroughputRead(ctx context.Context, c *cursor, jump bool) {
	demand := core.UsenetPlaybackDemandFrom(ctx)
	if c == nil || demand.Report == nil || s.playRate.Load() <= 0 || core.IsBackgroundCheck(ctx) {
		return
	}
	t := &s.throughput
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cursor != c || jump {
		t.cursor = c
		t.epoch++
		t.at = time.Time{}
		t.active = false
		t.borrowing.Store(false)
		t.first, t.trialSince = time.Time{}, time.Time{}
		t.backups = nil
	}
	if !c.waited || jump {
		c.waited = true
		s.waitsUntil.Store(time.Now().Add(letOpenAtMost).UnixNano())
	}
	t.demand = demand
	s.sampleThroughput(t, time.Now())
}

func (s *source) throughputRoute(c *cursor) core.UsenetThroughputRoute {
	t := &s.throughput
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	var route core.UsenetThroughputRoute
	if t.cursor != c || s.ctx.Err() != nil || !s.sampleThroughput(t, now) || !t.active || !t.trialSince.IsZero() {
		return route
	}
	epoch := t.epoch
	// After a tier starts, give it time to take effect before escalating.
	lowWindow := !t.lowSince.IsZero() && now.Sub(t.lowSince) >= throughputLow
	starting := t.first.IsZero()
	route.Borrow = true
	route.AllowBackfill = starting || t.tier >= core.UsenetAssistBackfill || lowWindow && now.Sub(t.first) >= throughputLow
	route.Borrowed = func(primary, backup string, tier core.UsenetAssistTier) {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.epoch != epoch || !t.active || !t.trialSince.IsZero() {
			return
		}
		if t.first.IsZero() {
			t.first = time.Now()
			t.demand.Report(core.UsenetThroughputEvent{Delivered: t.rate, Needed: t.need})
		}
		t.tier = max(t.tier, tier)
		if t.backups == nil {
			t.backups = make(map[string]struct{})
		}
		// Bound names even across provider configuration reloads.
		if _, seen := t.backups[backup]; seen || len(t.backups) >= maxAdaptiveParallel {
			return
		}
		t.backups[backup] = struct{}{}
		t.primary = primary
		s.e.log.Info("Usenet playback added a backup provider", "primary", primary, "backup", backup,
			"delivered_bytes_per_second", t.rate, "needed_bytes_per_second", t.need)
	}
	return route
}

// sampleThroughput runs on existing playback reads and article dispatch. The
// caller holds t.mu. A busy window distinguishes slow supply from a viewer or
// encoder that has stopped asking for bytes.
func (s *source) sampleThroughput(t *playbackThroughput, now time.Time) bool {
	s.mu.Lock()
	c := t.cursor
	present := false
	for _, current := range s.cursors {
		present = present || current == c
	}
	if s.closed || !present || now.Sub(c.used) > activeStreamWindow {
		s.mu.Unlock()
		return false
	}
	off, window := c.requestBegin, c.window
	s.mu.Unlock()

	elapsed := now.Sub(t.at)
	if elapsed < throughputSample {
		return true
	}
	delivered := s.meter.snapshot()
	buffer := s.contiguousHotAhead(off, window)
	need := float64(s.playRate.Load()) * adaptiveHeadroom
	if t.demand.EncoderSpeed != nil {
		need *= max(1, t.demand.EncoderSpeed())
	}
	busy := delivered.Busy - t.delivery.Busy
	var rate float64
	if busy > 0 {
		rate = float64(delivered.Bytes-t.delivery.Bytes) / busy.Seconds()
	}
	switch {
	case t.at.IsZero() || elapsed > 3*throughputSample || off+window >= s.plan.size || busy <= 0:
		t.lowSince, t.goodSince, t.trialSince = time.Time{}, time.Time{}, time.Time{}
	case rate < need && busy >= elapsed/2:
		t.goodSince, t.trialSince = time.Time{}, time.Time{}
		if t.lowSince.IsZero() {
			t.lowSince, t.lowBuffer = t.at, t.buffer
		}
		t.lowBuffer = max(t.lowBuffer, t.buffer)
		remaining := throughputLow - now.Sub(t.lowSince)
		drain := need/adaptiveHeadroom - rate
		runningOut := drain > 0 && float64(buffer)/drain < max(remaining, predictiveRunway).Seconds()
		if !t.active && buffer < t.lowBuffer && buffer <= t.buffer && (remaining <= 0 || runningOut) {
			t.active = true
			t.tier = core.UsenetAssistRegular
		}
	case rate >= need:
		t.lowSince = time.Time{}
		if t.goodSince.IsZero() {
			t.goodSince = t.at
		}
		// Try ordinary priority during the second half of the recovery.
		// Otherwise the combined rate of two providers can falsely declare
		// that a still-slow primary recovered and cause a repeating stall.
		runway := min(float64(window)/2, need/adaptiveHeadroom*criticalRunway.Seconds())
		if t.active && float64(buffer) < runway {
			t.goodSince, t.trialSince = now, time.Time{}
		} else if t.active && t.trialSince.IsZero() && now.Sub(t.goodSince) >= throughputRecovery/2 {
			t.trialSince = now
			t.epoch++
		}
		if !t.trialSince.IsZero() && now.Sub(t.trialSince) >= throughputRecovery/2 && buffer >= t.buffer {
			t.active = false
			t.epoch++
			if !t.first.IsZero() {
				backups := make([]string, 0, len(t.backups))
				for name := range t.backups {
					backups = append(backups, name)
				}
				slices.Sort(backups)
				s.e.log.Info("Usenet playback returned to its primary provider", "primary", t.primary, "backups", backups,
					"delivered_bytes_per_second", rate, "needed_bytes_per_second", need)
				t.demand.Report(core.UsenetThroughputEvent{Recovered: true, Delivered: rate, Needed: need})
			}
			t.first, t.trialSince = time.Time{}, time.Time{}
			t.backups = nil
		}
	default:
		t.lowSince, t.goodSince, t.trialSince = time.Time{}, time.Time{}, time.Time{}
	}
	t.borrowing.Store(t.active && t.trialSince.IsZero())
	t.at, t.delivery, t.buffer, t.rate, t.need = now, delivered, buffer, rate, need
	if float64(buffer) >= min(float64(s.playRate.Load())*predictiveRunway.Seconds(), float64(s.plan.size-off)) {
		s.waitsUntil.Store(0)
	}
	return true
}

// Count actual completed contiguous bytes. The scheduler's frontier also
// includes pending requests, so it cannot tell whether the buffer drained.
func (s *source) contiguousHotAhead(off, window int64) int64 {
	var buffered int64
	lay := s.plan.layout()
	for _, pc := range lay.pieces(off, window) {
		if s.plan.uniformRAR && (!s.plan.isVerified(pc.vol) || s.plan.layout() != lay) {
			break
		}
		pf := s.plan.vols[pc.vol]
		next := pc.off
		for _, i := range pf.slotsFor(pc.off, pc.n) {
			begin, end, _ := pf.rangeOf(i)
			if end <= next {
				continue
			}
			if begin > next || !s.e.hot.has(segKey{s.rel.digest, pf.cacheSlot(i)}) {
				return buffered
			}
			limit := min(end, pc.off+pc.n)
			buffered += limit - next
			next = limit
			if next == pc.off+pc.n {
				break
			}
		}
		if next < pc.off+pc.n {
			break
		}
	}
	return buffered
}

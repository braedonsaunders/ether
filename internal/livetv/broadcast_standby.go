package livetv

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// steadyStandby is a backup input opened at its live edge while the primary
// shows stress (a delayed hot-standby switch). Its decoder is held by
// backpressure once its first pictures are buffered, so adopting it on
// failure splices media without a cold open, continuing exactly where it
// paused: a playlist input keeps the rest of the segment it fetched instead
// of waiting for the provider's next one. It holds its own provider
// connection, so it only exists while the account's budget has room.
type steadyStandby struct {
	src        StreamSource
	link       *steadyLink
	decoder    transcode.Decoder
	frames     chan transcode.RawFrame
	err        error
	opened     time.Time
	checkSince time.Time // nonzero when another candidate can follow a final refusal
	others     []StreamSource
	chosen     bool // the output goes on with it; held by the planner's lock
	produced   atomic.Bool
	failed     atomic.Bool
	done       chan struct{}
	cancel     context.CancelFunc // stops run, which may be parked on a full frames channel
	once       sync.Once

	releaseLookahead func()
}

// startSteadyStandby starts buffering the decoder's first frames.
func startSteadyStandby(ctx context.Context, src StreamSource, link *steadyLink, decoder transcode.Decoder, buffer int) *steadyStandby {
	ctx, cancel := context.WithCancel(ctx)
	sb := &steadyStandby{opened: time.Now(), src: src, link: link, decoder: decoder, frames: make(chan transcode.RawFrame, buffer), done: make(chan struct{}), cancel: cancel}
	go sb.run(ctx)
	return sb
}

func (sb *steadyStandby) ready() bool {
	return sb != nil && sb.produced.Load() && !sb.failed.Load()
}

func (sb *steadyStandby) run(ctx context.Context) {
	defer close(sb.done)
	defer close(sb.frames)
	for {
		frame, err := sb.decoder.Next(ctx)
		if err != nil {
			sb.err = err
			sb.failed.Store(true)
			return
		}
		if !frame.HeldPicture {
			sb.produced.Store(true)
		}
		select {
		case sb.frames <- frame:
		case <-ctx.Done():
			frame.ReleaseVideo()
			sb.err = ctx.Err()
			return
		}
	}
}

// adopt hands the standby's decoder to the channel clock.
func (sb *steadyStandby) adopt() transcode.Decoder {
	return &standbyDecoder{sb: sb}
}

func (sb *steadyStandby) close(s *Service) {
	if sb == nil {
		return
	}
	sb.once.Do(func() {
		sb.stop()
		sb.link.close(s)
	})
}

func (sb *steadyStandby) stop() {
	sb.cancel()
	sb.decoder.Close()
	<-sb.done
	for frame := range sb.frames {
		frame.ReleaseVideo()
	}
	if sb.releaseLookahead != nil {
		sb.releaseLookahead()
	}
}

type standbyDecoder struct{ sb *steadyStandby }

func (d *standbyDecoder) Next(ctx context.Context) (transcode.RawFrame, error) {
	select {
	case <-ctx.Done():
		return transcode.RawFrame{}, ctx.Err()
	case frame, ok := <-d.sb.frames:
		if !ok {
			return transcode.RawFrame{}, d.sb.err
		}
		return frame, nil
	}
}

// Close stops the decoder; the adopted link now belongs to the planner.
func (d *standbyDecoder) Close() error {
	d.sb.once.Do(d.sb.stop)
	return nil
}

func (d *standbyDecoder) StarvingErrors() (time.Duration, bool) {
	if source, ok := d.sb.decoder.(starving); ok {
		return source.StarvingErrors()
	}
	return 0, false
}

func (d *standbyDecoder) PictureAway() time.Duration { return pictureAway(d.sb.decoder) }

func (d *standbyDecoder) RetrySlowLiveVideo() bool {
	source, ok := d.sb.decoder.(slowLiveVideoRetrier)
	return ok && source.RetrySlowLiveVideo()
}

func (d *standbyDecoder) Diagnostics() string {
	if source, ok := d.sb.decoder.(interface{ Diagnostics() string }); ok {
		return "standby " + source.Diagnostics()
	}
	return "standby"
}

const steadyStandbyLinger = 30 * time.Second

func hasAccountBackup(c Channel, primary StreamSource) bool {
	for _, src := range c.StreamSources {
		if src.Enabled && src.ID != primary.ID && providerSourceID(c, src) == providerSourceID(c, primary) {
			return true
		}
	}
	return false
}

// watchStandby opens a backup when the primary input shows stress and
// keeps the spare through brief recoveries. A waiting viewer has priority.
// Stress is upstream data older than a second when little reserve remains,
// or, without that signal, a decoder that produced no picture for a second.
func (p *providerBroadcastPlanner) watchStandby(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	serial := 0
	var round standbyRound
	var grant *inputGrant
	var reserve bool
	defer func() {
		if grant != nil {
			grant.backupWaiting.Store(false)
		}
	}()
	var supply standbySupply
	var recovery standbyRecovery
	var pause time.Duration
	var lastStress time.Time
	var switchedSlow bool
	rests := make(standbyRests)
	// Often one login has one place: a backup is refused as long as the silent
	// input holds it. beside is the input whose backup found no place beside it.
	var beside *steadyAttempt
	var backup StreamSource
	left := "" // the input left for a backup that has not shown a picture yet
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		renewAt := p.s.o.Now()
		p.mu.Lock()
		a, sb := p.attempt, p.standby
		if a != nil && sb != nil {
			sb.chosen = false // the output went on with another input
		}
		if a != round.primary {
			p.recovered = false
		}
		p.mu.Unlock()
		if a != round.primary {
			previous := grant
			grant, reserve = nil, false
			if a != nil {
				grant = p.s.healthGrant(a.link.ss)
				reserve = hasAccountBackup(p.current(), a.src)
				if grant != nil {
					grant.backupWaiting.Store(reserve)
				}
			}
			if previous != nil && previous != grant {
				previous.backupWaiting.Store(false)
			}
			round = standbyRound{primary: a, rests: rests}
			supply = standbySupply{}
			recovery = standbyRecovery{}
			pause = steadyStarvedAfter
			if a != nil {
				pause = max(pause, 2*a.decoder.frame)
				if v := p.s.steadyDecodeVideo(a.link); v != nil && v.FrameRate >= 1 && v.FrameRate < 5 {
					pause = max(pause, time.Duration(2*float64(time.Second)/v.FrameRate))
				}
			}
		}
		// Open one at a time. A later candidate may never deliver, so
		// every opening gets the full picture hold.
		expired := sb != nil && !sb.produced.Load() && now.Sub(sb.opened) >= steadyHoldPicture
		// A refusal ends the opening even if the decoder keeps retrying.
		// Give untried candidates a turn before releasing the primary.
		refused := sb != nil && !sb.produced.Load() && p.s.inputRelay.door.full(p.channel.ID, sb.src.ID, sb.checkSince)
		if sb != nil && (sb.failed.Load() || expired || refused && !sb.checkSince.IsZero() || p.s.healthGrant(sb.link.ss).needsStreamRenewal(renewAt)) {
			p.mu.Lock()
			if p.standby != sb {
				p.mu.Unlock()
				continue // already adopted
			}
			p.standby = nil
			p.mu.Unlock()
			if !sb.produced.Load() {
				// A lingering standby can outlive the round that opened it.
				if round.tried == nil {
					round.lingering = sb.src.ID
				}
				round.reason = "backup opened without a picture"
			}
			if refused {
				beside, backup = a, sb.src
			}
			sb.close(p.s)
			// Reconsider the other alternatives immediately. Each busy
			// input still observes its own deadline.
			if !round.retry.IsZero() {
				round.retry = now
			}
			continue
		}
		if a == nil {
			// Between attempts: when the input's own transport has recovered
			// (the tap reconnected after the ladder backed off), open now
			// rather than at the backed-off retry time. Never trigger this
			// while a stalled current input is still open in a parallel race.
			p.mu.Lock()
			link, waiting, stalled := p.link, p.waiting, p.stalledAttempt
			p.mu.Unlock()
			if stalled == nil && waiting && link != nil && !link.closed.Load() {
				h, known := p.s.inputHealth(link.ss)
				p.mu.Lock()
				retry := p.retry
				if retry != nil && known && p.waiting && p.link == link && p.attempt == nil && p.stalledAttempt == nil &&
					p.ladder.resume(link.src.ID, renewAt, h.Connected && !h.Failed) {
					p.waiting = false
					p.retryAt = time.Time{}
				} else {
					retry = nil
				}
				p.mu.Unlock()
				if retry != nil {
					p.logger().Debug("live input recovered while waiting", "input", link.src.ID)
					retry()
				}
			}
			continue
		}
		if p.s.healthGrant(a.link.ss).needsStreamRenewal(renewAt) {
			p.mu.Lock()
			retry := p.retry
			if p.attempt == a && p.stalledAttempt == nil && retry != nil {
				p.attempt = nil
				p.ladder.next, p.ladder.liveEdge = a.src.ID, false
			} else {
				retry = nil
			}
			p.mu.Unlock()
			if retry != nil {
				p.logger().Info("live input renewing plugin stream", "input", a.src.ID)
				retry()
				continue
			}
		}
		h, healthy := p.s.inputHealth(a.link.ss)
		sinceDecoded := a.decoder.sinceDecoded(now)
		// The decoder reports complete pairs on the output clock. Allow
		// at least two ticks on low-rate outputs. Before the first pair
		// only the input can tell us that the channel has stopped.
		waiting := a.decoder.decodedAt.Load() == 0
		stressed, threshold := standbyStress(h, healthy, sinceDecoded)
		short := !switchedSlow && supply.behind(h, now, a.decoder)
		if switchedSlow && h.Kind == "hls" && h.Connected && !h.Failed && !waiting && sinceDecoded <= pause {
			// Warm on a late playlist while the last segment plays. Only
			// suppress further slow-input attempts after a takeover.
			stressed = false
		}
		if healthy && h.LiveSocket && !h.Failed && !waiting {
			if sinceDecoded <= pause {
				stressed = false
			}
			if h.ReserveDepth < standbyReserveFloor && sinceDecoded > max(steadyDecoderHung, pause) {
				stressed, threshold = true, steadyDecoderHung
			}
		}
		// Only the splice path decides when to leave continuing sound.
		// PictureAway covers the wait before the first held pair. Neither
		// signal may hide a failed tap or a complete input stall.
		held := a.decoder.heldAt.Load()
		soundOnly := !h.Failed && (held > a.decoder.decodedAt.Load() && now.Sub(time.Unix(0, held)) <= pause ||
			pictureAway(a.decoder.currentDecoder()) > 0 && (!healthy || h.DataAge <= steadyStress && !h.Stalled))
		if soundOnly {
			stressed, short = false, false
		}
		// A pending 509 is a reason to release a drained primary for
		// its only backup, never to abandon the decoder waiting for it.
		needsLine := false
		if sb != nil && !sb.produced.Load() {
			if g := p.s.healthGrant(sb.link.ss); g != nil && g.source == providerSourceID(p.current(), a.src) && g.lineRetry.Load() > 0 &&
				!p.otherStandbyReady(ctx, sb.others, &round, now) {
				needsLine = true
				beside, backup = a, sb.src
			}
		}
		if refused {
			beside, backup = a, sb.src // its decoder asks again by itself
		}
		if healthy && !h.Stalled && h.DataAge < time.Second {
			beside = nil // it sends again
		}
		if sinceDecoded > 0 && a.src.ID != left {
			left = ""
		}
		if sinceDecoded == 0 && p.placeStillTaken(a) {
			continue
		}
		if sinceDecoded > 0 || sb.ready() {
			p.mu.Lock()
			if sinceDecoded > 0 && a.src.ID == p.leftFor || sb.ready() && sb.src.ID == p.leftFor {
				p.leftFor = "" // it works
			}
			p.mu.Unlock()
		}
		// Switch on failure: once the primary stops delivering pictures past
		// its adapted threshold (or its tap gave up) a ready standby takes over
		// at once, before the clock's picture hold would expire.
		starved := !soundOnly && sinceDecoded > pause
		if starved && healthy && h.LiveSocket && !h.Failed && sinceDecoded < threshold {
			starved = false
		}
		lost := starved || healthy && h.Failed
		if sb.ready() && (short || lost) {
			p.mu.Lock()
			retry := p.retry
			if p.attempt == a && p.standby == sb {
				p.attempt = nil
				p.ladder.next, p.ladder.liveEdge = sb.src.ID, false
				sb.chosen = true
			} else {
				retry = nil
			}
			p.mu.Unlock()
			if retry != nil {
				if lost {
					rests.lost(a.src.ID, now)
				}
				if short && !lost {
					switchedSlow = true
					supply = standbySupply{}
				}
				p.s.recordSourceHealth(p.channel.ID, a.src, errSteadyStarved, false)
				p.logger().Info("live input lost", append([]any{"input", a.src.ID, "reason", errSteadyStarved, "next", sb.src.ID, "standby", true}, p.s.duplicateFailoverLogAttrs(p.channel, a.src, sb.src)...)...)
				retry()
			}
			continue
		}
		if stressed || short {
			lastStress = now
			recovery = standbyRecovery{}
			p.mu.Lock()
			p.recovered = false
			racing := p.stalledAttempt != nil
			p.mu.Unlock()
			if !racing && beside == a && (round.finished || sb == nil && round.retry.After(now) || sb != nil && sb.src.ID == backup.ID && (sb.checkSince.IsZero() || needsLine)) {
				// Asking again beside it changes nothing. One that stays silent
				// is left for the backup, with the decoder that waits for it.
				if healthy && h.Stalled && h.DataAge > standbyGone && (h.Kind != "hls" || waiting || lost) && p.leaveFor(a, backup) {
					left = a.src.ID
					rests.lost(a.src.ID, now)
					continue
				}
			}
			// Two inputs with short recurring gaps should not open each
			// other on every gap. A real outage needs all alternatives now.
			failed := h.Failed || h.Kind == "ts" && !h.LiveSocket || h.DataAge > standbyGone || sinceDecoded > standbyGone
			urgent := failed && !round.failed
			round.failed = failed
			if sb == nil && !racing && !round.finished && (urgent || !now.Before(round.retry)) {
				serial++
				p.openStandby(ctx, a.src, left, serial, h, threshold, &round)
				if grant != nil && round.finished {
					grant.backupWaiting.Store(false)
				}
			}
			continue
		}
		// A lone returning picture cannot clear the attempts for this
		// silence. Require a whole second of delivery or a rebuilt reserve.
		good := recovery.observe(a.decoder, now, !soundOnly && !waiting && sinceDecoded <= pause)
		// Only rearm after the same healthy stretch as the input ladder.
		if good >= time.Minute && len(rests) > 0 {
			clear(rests)
		}
		if good >= steadyDelivered {
			switchedSlow = false
			p.mu.Lock()
			if p.attempt == a {
				p.awayTried = nil
			}
			p.mu.Unlock()
		}
		recovered := good >= time.Second || healthy && h.ReserveDepth >= standbyReserveFloor
		if recovered && grant != nil {
			grant.backupWaiting.Store(reserve)
		}
		p.mu.Lock()
		p.recovered = recovered
		p.mu.Unlock()
		if (round.tried != nil || round.lingering != "") && recovered {
			if round.tried != nil && !round.finished && round.retry.IsZero() {
				p.logger().Info("live input kept", "input", a.src.ID, "reason", "primary recovered first")
			}
			round = standbyRound{primary: a, rests: rests}
		}
		p.mu.Lock()
		if recovered && now.Sub(lastStress) >= steadyStandbyLinger && p.attempt == a && p.standby == sb && sb != nil {
			p.standby = nil
		} else {
			sb = nil
		}
		p.mu.Unlock()
		if sb != nil {
			p.logger().Debug("live standby closed", "input", sb.src.ID)
			sb.close(p.s)
		}
	}
}

// standbyGone is how long an input is silent before it is left for a backup that
// did not open beside it.
const standbyGone = 4 * time.Second

// leaveFor gives a silent input up, and with it its place, and opens src. It does
// so once for a backup that then shows no picture.
func (p *providerBroadcastPlanner) leaveFor(a *steadyAttempt, src StreamSource) bool {
	p.mu.Lock()
	retry := p.retry
	if p.attempt != a || retry == nil || p.leftFor == src.ID {
		p.mu.Unlock()
		return false
	}
	p.attempt = nil
	p.leftFor, p.leftAt, p.backAt = src.ID, p.s.o.Now(), time.Time{}
	p.ladder.next, p.ladder.liveEdge = src.ID, false
	p.mu.Unlock()
	p.s.inputRelay.door.besideOnly(p.channel.ID, src.ID)
	p.s.recordSourceHealth(p.channel.ID, a.src, errSteadyStarved, false)
	p.logger().Info("live input lost", append([]any{"input", a.src.ID, "reason", errSteadyStarved, "next", src.ID, "standby", false}, p.s.duplicateFailoverLogAttrs(p.channel, a.src, src)...)...)
	retry()
	return true
}

// placeStillTaken goes on with the backup an input was left for when the input
// taken instead of it is refused too: the provider has not freed the place yet,
// and the backup's refusal said nothing about the backup.
func (p *providerBroadcastPlanner) placeStillTaken(a *steadyAttempt) bool {
	p.mu.Lock()
	retry := p.retry
	if p.attempt != a || retry == nil || p.leftFor == "" || a.src.ID == p.leftFor || p.backAt.IsZero() || !p.s.inputRelay.door.full(p.channel.ID, a.src.ID, p.backAt) {
		p.mu.Unlock()
		return false
	}
	p.attempt, p.backAt = nil, time.Time{}
	p.ladder.next, p.ladder.liveEdge = p.leftFor, false
	next := p.leftFor
	p.mu.Unlock()
	p.logger().Info("live input refused", "input", a.src.ID, "next", next)
	retry()
	return true
}

const standbyReserveFloor = 2 * time.Second

func standbyStress(h UpstreamHealth, hasHealth bool, sinceDecoded time.Duration) (bool, time.Duration) {
	threshold := steadyStress
	if !hasHealth {
		return sinceDecoded > threshold, threshold
	}
	if h.StallAfter > tapStallAfter {
		threshold = h.StallAfter
	}
	// A stall also clears Connected. Use LiveSocket to distinguish a
	// quiet TS connection from a disconnected one.
	if h.Failed {
		return true, threshold
	}
	if h.bufferedEOFReconnect {
		return sinceDecoded > steadyStress, threshold
	}
	if !h.Connected && (!h.Stalled || h.Kind == "ts" && !h.LiveSocket) {
		return true, threshold
	}
	lowReserve := h.ReserveDepth < standbyReserveFloor
	// A learned batch interval can protect a covered pause. Once
	// reserve is low, start warming the backup while pictures remain.
	if lowReserve && h.LiveSocket && h.DataAge > steadyStress {
		return true, steadyStress
	}
	if h.Stalled {
		// Reserve covers a quiet input, not a decoder that stopped producing.
		return lowReserve || sinceDecoded > steadyStress, threshold
	}
	pictureThreshold := h.pictureThreshold()
	if h.LiveSocket && pictureThreshold > tapStallAfter && h.DataAge < pictureThreshold && sinceDecoded < pictureThreshold {
		return false, pictureThreshold
	}
	return sinceDecoded > steadyStress || lowReserve && h.DataAge > threshold, threshold
}

// Count source pairs, not calls to the decoder. A half-speed source
// can supply a frame on every watch tick without keeping up.
type standbyRecovery struct {
	start time.Time
	pairs int64
	good  time.Duration
}

func (r *standbyRecovery) observe(d *providerBroadcastDecoder, now time.Time, active bool) time.Duration {
	if !active {
		*r = standbyRecovery{}
		return 0
	}
	n := d.realPairs.Load()
	elapsed := now.Sub(r.start)
	if r.start.IsZero() || elapsed >= time.Second {
		if !r.start.IsZero() && time.Duration(n-r.pairs)*d.frame+d.frame >= elapsed {
			r.good += elapsed
		} else {
			r.good = 0
		}
		r.start, r.pairs = now, n
	}
	return r.good
}

// Compare the transport clock only at fresh arrivals. Sampling in
// the middle of a healthy batch pause would mistake it for lost media.
type standbySupply struct {
	at         time.Time
	edge, last int64
	short      bool
}

func (s *standbySupply) behind(h UpstreamHealth, now time.Time, d *providerBroadcastDecoder) bool {
	// HLS reports lateness from the next segment due, not an edge
	// PTS. Require both a late playlist and too few delivered pairs.
	if h.Kind == "hls" && h.ReserveDepth < standbyReserveFloor {
		pairs := d.realPairs.Load()
		if elapsed := now.Sub(s.at); s.at.IsZero() || elapsed >= slowDecodeWindow {
			delivered := time.Duration(pairs-s.edge) * d.frame
			s.short = !s.at.IsZero() && delivered > 0 && delivered < elapsed*3/4
			s.at, s.edge = now, pairs
		}
		return s.short && h.DataAge > steadyStress
	}
	if h.Kind != "ts" || !h.LiveSocket || h.EdgePTS < 0 || h.DataAge > steadyStress || h.ReserveDepth >= standbyReserveFloor {
		*s = standbySupply{}
		return false
	}
	if s.last == h.EdgePTS {
		return s.short
	}
	s.last = h.EdgePTS
	if elapsed := now.Sub(s.at); s.at.IsZero() || elapsed >= slowDecodeWindow {
		ticks := (h.EdgePTS - s.edge + tsWrap) % tsWrap
		// Require a quarter of the media missing over a full decode
		// window. A real silence resets the sample so it cannot condemn
		// the source just as normal delivery resumes.
		want := elapsed.Milliseconds() * tsClockHz / 1000
		s.short = !s.at.IsZero() && ticks > 0 && ticks < want*3/4
		s.edge, s.at = h.EdgePTS, now
	}
	return s.short
}

// A decoder error must not put the same input back at the head of
// the list. A new primary or resumed pictures start a fresh round.
type standbyRound struct {
	primary   *steadyAttempt
	tried     map[string]bool
	lingering string
	failed    bool
	reason    string
	finished  bool
	retry     time.Time
	rests     standbyRests
}

// Both delays belong to an input, across short recoveries. Only the
// delay after a loss can be waived during a complete outage.
type standbyRests map[string]standbyRest
type standbyRest struct {
	plugin    providerInputRef
	renewAt   time.Time
	lostUntil time.Time
	tries     int
	next      time.Time
}

func (r standbyRests) lost(id string, now time.Time) {
	v := r[id]
	v.lostUntil = now.Add(time.Minute)
	r[id] = v
}

// Merges and automatic backups assign their own IDs but keep the
// original plugin reference. A live grant for that reference on the
// same account can signal an unannounced rotation. Resolve afresh and
// let admission check the actual address and headers.
func (p *providerBroadcastPlanner) pluginRefresh(src StreamSource, rest standbyRest) bool {
	if !rest.renewAt.IsZero() && !p.s.o.Now().Before(rest.renewAt) {
		return true
	}
	want := cmp.Or(src.streamOpenURL, src.URL)
	if !isPluginStreamURL(want) {
		return false
	}
	account := providerSourceID(p.current(), src)
	found := false
	p.s.inputRelay.health.Range(func(_, value any) bool {
		g := value.(*inputGrant)
		found = g.source == account && !g.finite && g.ctx.Err() == nil && cmp.Or(g.histSrc.streamOpenURL, g.histSrc.URL) == want
		return !found
	})
	return found
}

func (round *standbyRound) retryAt(at time.Time) {
	if round.retry.IsZero() || at.Before(round.retry) {
		round.retry = at
	}
}

// A final refusal frees the standby's place. During a paced retry,
// check which alternatives have room while the standby still holds it.
func (p *providerBroadcastPlanner) otherStandbyReady(ctx context.Context, others []StreamSource, round *standbyRound, now time.Time) bool {
	for _, other := range others {
		rest := round.rests[other.ID]
		if now.Before(rest.next) || !round.failed && now.Before(rest.lostUntil) {
			continue
		}
		if p.standbyRoom(ctx, other, rest.plugin) || p.pluginRefresh(other, rest) {
			return true
		}
	}
	return false
}

// The actual grant still arbitrates admission. Avoid resolving a provider
// URL just to rediscover a local limit on every retry.
func (p *providerBroadcastPlanner) standbyRoom(ctx context.Context, src StreamSource, join providerInputRef) bool {
	account := providerSourceID(p.current(), src)
	limit := p.s.sourceConnectionLimit(ctx, account)
	if limit <= 0 {
		return true
	}
	// A full account can still share an existing upstream. Derive the
	// grant key only for a direct URL, without contacting a resolver.
	if join.source != account {
		join = providerInputRef{}
	}
	if src.streamOpenURL == "" && validHTTP(src.URL) {
		if headers, err := p.s.upstreamHeaders(ctx, p.current(), src); err == nil {
			join = providerInputRef{account, providerInputKey(src.URL, headers, src.Headers)}
		}
	}
	r := &p.s.inputRelay.taps
	r.mu.Lock()
	defer r.mu.Unlock()
	if join.key != "" && r.inputs[account][join.key] > 0 {
		return true
	}
	return r.inUseLocked(account) < limit
}

// openStandby opens a backup beside primary. The input just left stays closed: it
// would take the place it was left for.
func (p *providerBroadcastPlanner) openStandby(ctx context.Context, primary StreamSource, left string, serial int, h UpstreamHealth, threshold time.Duration, round *standbyRound) {
	c := p.current()
	if round.tried == nil {
		round.tried = make(map[string]bool)
		if round.lingering != "" {
			round.tried[round.lingering] = true
		} else {
			round.reason = "no backup"
		}
	}
	candidates := p.s.orderedSourceCandidates(c, primary.ID, left)
	eligible := func(src StreamSource) bool {
		p.mu.Lock()
		parked := p.ladder.sources[src.ID] != nil && p.ladder.sources[src.ID].parked.After(p.s.o.Now())
		p.mu.Unlock()
		return !parked && !round.tried[src.ID]
	}
	retrying := !round.retry.IsZero()
	round.retry = time.Time{}
	for _, src := range candidates {
		if !eligible(src) {
			continue
		}
		refusal := round.rests[src.ID]
		if !round.failed && time.Now().Before(refusal.lostUntil) {
			round.retryAt(refusal.lostUntil)
			continue
		}
		if time.Now().Before(refusal.next) {
			round.retryAt(refusal.next)
			continue
		}
		if (retrying || refusal.tries > 0) && !p.standbyRoom(ctx, src, refusal.plugin) && !p.pluginRefresh(src, refusal) {
			round.retryAt(time.Now().Add(3 * time.Second))
			continue
		}
		round.tried[src.ID] = true
		requested := time.Now()
		link, err := p.s.linkSteadySource(context.WithValue(ctx, spareKey{}, true), c, src, "broadcast-"+c.ID+steadyStandbyID+"-"+strconv.Itoa(serial), 0)
		if err != nil {
			if errors.Is(err, ErrProviderBusy) {
				// Short recoveries may never reset the delays. Keep checking
				// a busy opener occasionally so a newly free backup can return.
				delay := 5 * time.Minute
				rests := [...]time.Duration{3 * time.Second, 10 * time.Second, 30 * time.Second}
				if refusal.tries < len(rests) {
					delay = rests[refusal.tries]
					refusal.tries++
				}
				var busy *busyPluginInput
				if errors.As(err, &busy) {
					refusal.plugin, refusal.renewAt = busy.ref, busy.renewAt
				}
				refusal.next = time.Now().Add(delay)
				delete(round.tried, src.ID)
				round.retryAt(refusal.next)
				round.rests[src.ID] = refusal
				round.reason = "no free connection"
			} else {
				round.reason = "backup unavailable"
			}
			// A busy account has no room for a second connection; never
			// overlap a capped account.
			continue
		}
		delete(round.rests, src.ID)
		input, err := p.s.relayInputLive(link.ss)
		var decoder transcode.Decoder
		if err == nil {
			paired, picturesIn := p.s.pairedInput(link.ss, input)
			decoder, err = p.runner.StartDecoder(ctx, transcode.DecoderRequest{SessionID: link.ss.info.ID, Channel: link.ss.info.Channel.ID, InputURL: paired, Format: p.format, Live: true, PoolVideo: true, InputFormat: link.format, InputVideo: p.s.steadyDecodeVideo(link), LiveDecode: &link.decode, LiveInputKey: link.decodeInputKey(), PicturesIn: picturesIn})
		}
		if err != nil {
			round.reason = "backup decoder unavailable"
			link.close(p.s)
			continue
		}
		depth, releaseLookahead := transcode.ReserveRawLookahead(p.format, 1, max(1, p.format.FPSNum/p.format.FPSDen/2))
		sb := startSteadyStandby(ctx, src, link, decoder, depth)
		sb.releaseLookahead = releaseLookahead
		for _, other := range candidates {
			if eligible(other) {
				sb.checkSince = requested
				sb.others = append(sb.others, other)
			}
		}
		p.mu.Lock()
		if p.standby != nil || ctx.Err() != nil {
			p.mu.Unlock()
			sb.close(p.s)
			return
		}
		p.standby = sb
		p.mu.Unlock()
		// The output goes on with it, or a recording would have a gap without it.
		keptLocked := func(records bool) bool { return sb.chosen || records && !p.recovered }
		forget := p.s.inputRelay.taps.holdSpareFor(providerSourceID(c, src), func() bool {
			records := p.s.recorder.records(c.ID)
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.standby == sb && keptLocked(records)
		}, func() <-chan struct{} {
			records := p.s.recorder.records(c.ID)
			p.mu.Lock()
			spare := p.standby == sb && !keptLocked(records)
			if spare {
				p.standby = nil
			}
			p.mu.Unlock()
			if !spare {
				return nil
			}
			return aside(func() { sb.close(p.s) })
		})
		context.AfterFunc(link.ss.ctx, forget)
		p.logger().Info("live standby opened", append([]any{"input", src.ID, "primary", primary.ID,
			"silence", h.DataAge, "threshold", threshold, "reserve", h.ReserveDepth}, p.s.duplicateFailoverLogAttrs(c, primary, src)...)...)
		return
	}
	round.finished = round.retry.IsZero()
	if !retrying {
		p.logger().Info("live input kept", "input", primary.ID, "reason", round.reason)
	}
}

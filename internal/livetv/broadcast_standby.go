package livetv

import (
	"context"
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
	src      StreamSource
	link     *steadyLink
	decoder  transcode.Decoder
	frames   chan transcode.RawFrame
	err      error
	produced atomic.Bool
	failed   atomic.Bool
	done     chan struct{}
	cancel   context.CancelFunc // stops run, which may be parked on a full frames channel
	once     sync.Once

	releaseLookahead func()
}

// startSteadyStandby starts buffering the decoder's first frames.
func startSteadyStandby(ctx context.Context, src StreamSource, link *steadyLink, decoder transcode.Decoder, buffer int) *steadyStandby {
	ctx, cancel := context.WithCancel(ctx)
	sb := &steadyStandby{src: src, link: link, decoder: decoder, frames: make(chan transcode.RawFrame, buffer), done: make(chan struct{}), cancel: cancel}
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
		sb.produced.Store(true)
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

// watchStandby opens a backup when the primary input shows stress and
// closes it once the primary has stayed healthy for steadyStandbyLinger.
// Stress is upstream data older than a second when little reserve remains,
// or, without that signal, a decoder that produced no picture for a second.
func (p *providerBroadcastPlanner) watchStandby(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	serial := 0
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
		p.mu.Unlock()
		if sb != nil && (sb.failed.Load() || p.s.healthGrant(sb.link.ss).needsStreamRenewal(renewAt)) {
			p.mu.Lock()
			if p.standby == sb {
				p.standby = nil
			}
			p.mu.Unlock()
			if !sb.produced.Load() && p.s.inputRelay.door.full(p.channel.ID, sb.src.ID, time.Time{}) {
				beside, backup = a, sb.src
			}
			sb.close(p.s)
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
		stressed, threshold := standbyStress(h, healthy, sinceDecoded)
		if sb != nil && !sb.produced.Load() && p.s.inputRelay.door.full(p.channel.ID, sb.src.ID, time.Time{}) {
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
		starved := a.decoder.starved(now)
		if starved && healthy && h.LiveSocket && !h.Failed && sinceDecoded < h.pictureThreshold() {
			starved = false
		}
		if sb.ready() && (starved || healthy && h.Failed) {
			p.mu.Lock()
			retry := p.retry
			if p.attempt == a && p.standby == sb {
				p.attempt = nil
				p.ladder.next, p.ladder.liveEdge = sb.src.ID, false
			} else {
				retry = nil
			}
			p.mu.Unlock()
			if retry != nil {
				p.s.recordSourceHealth(p.channel.ID, a.src, errSteadyStarved, false)
				p.logger().Info("live input lost", append([]any{"input", a.src.ID, "reason", errSteadyStarved, "next", sb.src.ID, "standby", true}, p.s.duplicateFailoverLogAttrs(p.channel, a.src, sb.src)...)...)
				retry()
			}
			continue
		}
		if stressed {
			p.mu.Lock()
			p.lastStress = now
			racing := p.stalledAttempt != nil
			p.mu.Unlock()
			if !racing && beside == a {
				// Asking again beside it changes nothing. One that stays silent
				// is left for the backup, with the decoder that waits for it.
				if healthy && h.Stalled && h.DataAge > standbyGone && p.leaveFor(a, backup) {
					left = a.src.ID
				}
				continue
			}
			if sb == nil && !racing {
				serial++
				p.openStandby(ctx, a.src, left, serial, h, threshold)
			}
			continue
		}
		p.mu.Lock()
		quiet := now.Sub(p.lastStress) >= steadyStandbyLinger
		if quiet && p.standby == sb && sb != nil {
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
	if h.Stalled {
		// Reserve covers a quiet input, not a decoder that stopped producing.
		return lowReserve || sinceDecoded > steadyStress, threshold
	}
	pictureThreshold := h.pictureThreshold()
	if h.LiveSocket && pictureThreshold > tapStallAfter && h.DataAge < pictureThreshold && sinceDecoded < pictureThreshold {
		return false, threshold
	}
	return sinceDecoded > steadyStress || lowReserve && h.DataAge > threshold, threshold
}

// openStandby opens a backup beside primary. The input just left stays closed: it
// would take the place it was left for.
func (p *providerBroadcastPlanner) openStandby(ctx context.Context, primary StreamSource, left string, serial int, h UpstreamHealth, threshold time.Duration) {
	c := p.channel
	for _, src := range p.s.orderedSourceCandidates(c, primary.ID, left) {
		p.mu.Lock()
		parked := p.ladder.sources[src.ID] != nil && p.ladder.sources[src.ID].parked.After(p.s.o.Now())
		p.mu.Unlock()
		if parked {
			continue
		}
		link, err := p.s.linkSteadySource(ctx, c, src, "broadcast-"+c.ID+steadyStandbyID+"-"+strconv.Itoa(serial), 0)
		if err != nil {
			// A busy account has no room for a second connection; never
			// overlap a capped account.
			continue
		}
		input, err := p.s.relayInputLive(link.ss)
		var decoder transcode.Decoder
		if err == nil {
			paired, picturesIn := p.s.pairedInput(link.ss, input)
			decoder, err = p.runner.StartDecoder(ctx, transcode.DecoderRequest{SessionID: link.ss.info.ID, Channel: link.ss.info.Channel.ID, InputURL: paired, Format: p.format, Live: true, PoolVideo: true, InputFormat: link.format, InputVideo: p.s.steadyDecodeVideo(link), LiveDecode: &link.decode, LiveInputKey: link.decodeInputKey(), PicturesIn: picturesIn})
		}
		if err != nil {
			link.close(p.s)
			continue
		}
		depth, releaseLookahead := transcode.ReserveRawLookahead(p.format, 1, max(1, p.format.FPSNum/p.format.FPSDen/2))
		sb := startSteadyStandby(ctx, src, link, decoder, depth)
		sb.releaseLookahead = releaseLookahead
		p.mu.Lock()
		if p.standby != nil || ctx.Err() != nil {
			p.mu.Unlock()
			sb.close(p.s)
			return
		}
		p.standby = sb
		p.mu.Unlock()
		p.logger().Info("live standby opened", append([]any{"input", src.ID, "primary", primary.ID,
			"silence", h.DataAge, "threshold", threshold, "reserve", h.ReserveDepth}, p.s.duplicateFailoverLogAttrs(c, primary, src)...)...)
		return
	}
}

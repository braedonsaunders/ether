package livetv

import (
	"context"
	"sync/atomic"
	"time"
)

// A copy whose picture stays damaged is converted by an encoder started beside it. The
// copy goes on until that encoder has caught up with it, so the viewer and a recording
// of the channel do not wait for it. At the change up to half of one of the encoder's
// pieces is repeated or missed where the two sides do not cut at the same places.
const (
	// overlapLimit is how long the encoder has to catch up. After that the channel
	// stays a copy, and this producer asks for no other encoder.
	overlapLimit = 30 * time.Second
	// overlapProof is how much the encoder must have made: two pieces, so that its
	// speed can be told.
	overlapProof = 4 * time.Second
	// overlapLevel is how far behind the copy it may be and still have listed everything
	// the copy has: the two do not cut to the millisecond. Until then the change waits, or
	// the list would stand still while the encoder makes what was skipped.
	overlapLevel = 200 * time.Millisecond
	// overlapPatience is how long an encoder that keeps pace is given to draw level.
	// Then the smallest distance it has shown is as good as it gets.
	overlapPatience = 10 * time.Second
	// overlapBehind is the most that distance may be, about the encoder's own start.
	overlapBehind = 4 * time.Second
	// overlapPace is the least share of the channel's speed it must make pieces at.
	overlapPace = 0.9
	overlapLook = 200 * time.Millisecond
)

type damageOverlap struct {
	relayHedge
	from  *pieceStart // where the encoder was told to begin
	taken time.Duration
	since time.Time
	stop  context.CancelFunc
	// again: this trial takes the place of one whose encoder was started anew.
	again bool
	// firstMade and firstAt are what the encoder had when it first listed a piece, and
	// when (run loop only).
	firstMade time.Duration
	firstAt   time.Time
	// provedAt is when it had first made enough and kept pace, least the smallest
	// distance behind the copy since (run loop only).
	provedAt time.Time
	least    time.Duration
	// made is the media the encoder has listed; failed, that its list can't be had.
	made   atomic.Int64
	failed atomic.Bool
}

// watch counts what the encoder lists. Off the run loop: a list can be slow to answer,
// and the copy goes on meanwhile.
func (o *damageOverlap) watch(ctx context.Context) {
	origin := &localRelayOrigin{hls: o.hls}
	for ctx.Err() == nil {
		body, _, err := origin.media(ctx)
		if err != nil {
			if ctx.Err() == nil {
				o.failed.Store(true)
			}
			return
		}
		if m, ok := parseMediaPlaylist(body, nil); ok && len(m.segments) > 0 {
			var made time.Duration
			for _, s := range m.segments {
				made += s.dur
			}
			// The list only names the newest pieces: its sequence counts the ones before.
			made += time.Duration(m.segments[0].msn) * m.segments[0].dur
			o.made.Store(int64(made))
		}
		select {
		case <-ctx.Done():
		case <-time.After(overlapLook):
		}
	}
}

// keepsDamaged reports that a damaged piece belongs on a running copy's playlist: the
// copy goes on beside an encoder that begins with the piece after it, or stays a copy.
func (p *relayProducer) keepsDamaged() bool {
	if p.web || !p.tl.started() {
		return false
	}
	p.mu.Lock()
	stays, ingest := p.noConverter, p.ingest
	p.mu.Unlock()
	return stays || ingest != nil && p.nextPiece() != nil
}

// overlapDamage starts an encoder beside the copy, beginning with the first piece the
// copy has not handed out. False leaves the change to escalate.
func (p *relayProducer) overlapDamage(ctx context.Context) bool {
	from := p.nextPiece()
	if p.web || from == nil {
		return false
	}
	next, ok := p.reencodeDecision()
	if !ok {
		return false
	}
	p.mu.Lock()
	info, taken := p.info, p.ingest.taken
	p.mu.Unlock()
	p.dropHedge()
	next = p.keepPicture(info, next)
	cut := p.s.latencyPolicy().SegmentDuration()
	from.join()
	p.launchMu.Lock()
	sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	launch, err := p.launch(sctx, info, next, cut, false)
	cancel()
	p.launchMu.Unlock()
	if err != nil {
		from.leave()
		p.log.Warn("owned relay stays a copy: no encoder could be started", Diagnose("relay_overlap", err).LogAttrs()...)
		// No encoder is free, perhaps: asked again later, as before.
		p.staysCopied()
		return true
	}
	wctx, stop := context.WithCancel(ctx)
	o := &damageOverlap{relayHedge: relayHedge{relayLaunch: launch, dec: next}, from: from, taken: taken, since: time.Now(), stop: stop}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		o.end()
		return true
	}
	p.damageTrial = o
	p.mu.Unlock()
	go o.watch(wctx)
	p.log.Warn("owned relay starting a re-encode beside the damaged copy", "producer", launch.id)
	return true
}

func (o *damageOverlap) end() {
	if o == nil {
		return
	}
	o.stop()
	o.from.leave()
	o.close()
}

func (p *relayProducer) trial() *damageOverlap {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.damageTrial
}

// dropTrial ends an encoder whose turn will not come: another change of producer goes
// first. The copy, or what takes its place, is looked at for damage afresh.
func (p *relayProducer) dropTrial() {
	p.mu.Lock()
	o := p.damageTrial
	p.damageTrial = nil
	p.mu.Unlock()
	if o == nil {
		return
	}
	p.damaged.Store(false)
	p.badSegments, p.badMedia = 0, 0
	o.end()
}

// gaveUpConverting keeps a damaged channel a copy for as long as this producer runs.
func (p *relayProducer) gaveUpConverting() {
	p.mu.Lock()
	p.noConverter = true
	p.mu.Unlock()
	p.staysCopied()
}

// lookAtTrial makes the encoder the producer once it has caught up with the copy, and
// gives it up when it fails or takes too long. True: the producer changed.
func (p *relayProducer) lookAtTrial(ctx context.Context, o *damageOverlap) bool {
	// A second run reads the input over again, so what it lists can't be counted with what
	// the first one did. One new trial takes its place.
	if h, ok := o.hls.(interface{ Runs() int }); ok && h.Runs() > 1 {
		p.log.Warn("owned relay gives up a re-encode that was started anew", "again", o.again)
		p.dropTrial()
		if o.again {
			p.gaveUpConverting()
			return false
		}
		p.damaged.Store(true)
		p.overlapDamage(ctx)
		if t := p.trial(); t != nil {
			t.again = true
		} else {
			p.damaged.Store(false)
		}
		return false
	}
	p.mu.Lock()
	behind := p.ingest.taken - o.taken
	p.mu.Unlock()
	made := time.Duration(o.made.Load())
	if made > 0 && o.firstAt.IsZero() {
		o.firstMade, o.firstAt = made, time.Now()
	}
	// It goes on as fast as the channel plays, or has everything the copy has handed
	// out already.
	keeps := !o.firstAt.IsZero() && (made >= behind ||
		float64(made-o.firstMade) >= overlapPace*float64(time.Since(o.firstAt)))
	ready := !o.failed.Load() && keeps && made >= overlapProof
	gap := behind - made
	if ready {
		if o.provedAt.IsZero() {
			o.provedAt, o.least = time.Now(), gap
		}
		o.least = min(o.least, gap)
	}
	// An encoder that never draws level changes at its smallest distance, and at the
	// latest when its time is up.
	nearest := gap <= overlapBehind && (time.Since(o.since) >= overlapLimit ||
		!o.provedAt.IsZero() && time.Since(o.provedAt) >= overlapPatience && gap <= o.least+overlapLevel)
	switch {
	case ready && (gap <= overlapLevel || nearest):
	case o.failed.Load() || time.Since(o.since) >= overlapLimit:
		p.log.Warn("owned relay stays a copy: the re-encode did not keep up", "made", made, "copied", behind, "failed", o.failed.Load())
		p.dropTrial()
		p.gaveUpConverting()
		return false
	default:
		return false
	}
	p.mu.Lock()
	if p.damageTrial != o {
		p.mu.Unlock()
		return false
	}
	p.damageTrial = nil
	p.escalated = true
	info := p.info
	p.mu.Unlock()
	o.stop()
	p.log.Warn("owned relay switching producer to re-encode", "reason", "input damage: the re-encode has caught up", "made", made, "copied", behind, "began_there", o.from.used.Load())
	if err := p.adoptLaunch(o.relayLaunch, info, o.dec, p.s.latencyPolicy().SegmentDuration(), false); err != nil {
		o.from.leave()
		o.close()
		return false
	}
	// What the copy has handed out meanwhile is not to come twice.
	p.ingest.skip = behind
	return true
}

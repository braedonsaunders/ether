package livetv

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// What a source's history tells the owner, how long a copy's pieces are, and the
// mid-session hand-off of a Direct relay to Steady. The history converts no start:
// every start copies what the viewer can take, and what breaks in it converts it.

const (
	// historyDamagePerHour is the damage rate at which source reports speak of damage.
	historyDamagePerHour = 1.0
	// historyKeyframeGap marks long GOPs in source reports.
	historyKeyframeGap = 4 * time.Second

	// A session escalates to Steady after this many slate episodes or
	// format reopens inside churnWindow.
	churnEvents = 2
	churnWindow = 10 * time.Minute
	// steadyRetry is how long a refused hand-off waits before asking again.
	steadyRetry = 2 * time.Minute
)

// relayCopyGOP uses the current tap's cadence, falling back to a matching
// probe until the tap has seen enough keyframes to measure it.
func (s *Service) relayCopyGOP(ss *session, info core.MediaInfo) time.Duration {
	if gop := s.tuneSourceGOP(ss); gop > 0 {
		return gop
	}
	if facts := s.lastTuneFacts(ss); facts != nil && sameTuneStreams(&facts.Info, &info) {
		return facts.GOP
	}
	return 0
}

// piecesTooLong reports an app that can't open a copy of this source, because a copy is
// cut only at a full picture. Plex Web opened all of 4 s, seldom those of 6 s, none of 8 s.
func (s *Service) piecesTooLong(ss *session, info core.MediaInfo) bool {
	if !strings.EqualFold(ss.caps.Product, "Plex Web") {
		return false
	}
	h, _ := s.sourceHistory(ss.info.Channel.ID, ss.inputSource)
	return max(s.relayCopyGOP(ss, info), h.MaxKeyframeGap()) > 4500*time.Millisecond
}

const relayCopyTargetLimit = 12 * time.Second

func (s *Service) relayCopyTarget(ss *session, info core.MediaInfo, cut time.Duration) time.Duration {
	target := cut
	if gop := s.relayCopyGOP(ss, info); gop > cut {
		// The muxer waits until the first keyframe after its requested cut.
		target = max(target, min(gop+cut, relayCopyTargetLimit))
	}
	if transcode.HEVC4K(info) {
		// A short UHD probe can see only a regular part of a variable GOP
		// sequence. Leave room for irregular cuts such as 8.008 or 10.01 s.
		target = max(target, 11*time.Second)
	}
	return ((target + time.Second - 1) / time.Second) * time.Second
}

// LearnedSourceHealth is the owner-facing summary of a source's history. Only what is present is set.
type LearnedSourceHealth struct {
	// Damage: picture or sound damage seen recently.
	Damage bool `json:"damage,omitempty"`
	// LongGOP: keyframes too far apart to copy without delay.
	LongGOP bool `json:"longGop,omitempty"`
	// StallsPerHour of received media, rounded; 0 when under one.
	StallsPerHour int `json:"stallsPerHour,omitempty"`
	// FormatChanges recently seen (program or codec changes).
	FormatChanges int `json:"formatChanges,omitempty"`
}

// learnedHealth summarises a source's history for the owner, or nil when
// there is nothing to say.
func (s *Service) learnedHealth(channelID string, src StreamSource) *LearnedSourceHealth {
	h, ok := s.sourceHistory(channelID, src)
	if !ok {
		return nil
	}
	l := LearnedSourceHealth{
		Damage:        h.DamageEvents > 0 && h.DamagePerHour() >= historyDamagePerHour,
		LongGOP:       h.MaxKeyframeGap() >= historyKeyframeGap,
		StallsPerHour: int(h.StallsPerHour() + 0.5),
		FormatChanges: int(h.FormatChanges),
	}
	if l == (LearnedSourceHealth{}) {
		return nil
	}
	return &l
}

// noteRelayEnd records the mode a relay session ended in.
func (p *relayProducer) noteRelayEnd() {
	ss := p.sess.Load()
	if ss == nil {
		return
	}
	ss.mu.Lock()
	c, src := ss.info.Channel, ss.inputSource
	ss.mu.Unlock()
	p.mu.Lock()
	mode := "transcode"
	switch {
	case p.steady != nil:
		mode = "steady"
	case p.dec.VideoCopy:
		mode = "copy"
	}
	p.mu.Unlock()
	p.s.noteSourceMode(c.ID, src, mode, "ok")
}

// churn counts a slate episode or format reopen and reports whether the
// session has seen enough inside churnWindow to ask for Steady.
func (p *relayProducer) churn(now time.Time) bool {
	kept := p.churnAt[:0]
	for _, at := range p.churnAt {
		if now.Sub(at) < churnWindow {
			kept = append(kept, at)
		}
	}
	p.churnAt = append(kept, now)
	return len(p.churnAt) >= churnEvents
}

// wantSteady starts a hand-off to Steady in the background, where Steady
// would have been allowed for this channel and capacity is free. The relay
// keeps producing meanwhile; the run loop splices the feed in once it has
// its cushion. Only a TS relay can hand off: an fMP4 playlist cannot drop
// its init section at a discontinuity.
func (p *relayProducer) wantSteady(ctx context.Context, class string) {
	// The relay's own ways stay: another input, the reconnect screen with sound like
	// the channel's, an encoder of its own that keeps the sound.
	if steadyChangesSound(p.caps, p.tl) {
		return
	}
	p.mu.Lock()
	busy := p.closed || p.steady != nil || p.steadyReady != nil || p.steadyBusy || time.Now().Before(p.steadyRetryAt) || p.dec.Container == transcode.ContainerFMP4
	if !busy {
		p.steadyBusy = true
	}
	p.mu.Unlock()
	if busy {
		return
	}
	ss := p.sess.Load()
	p.mu.Lock()
	info := p.info
	p.steadyLesser = aboveSteady(info.Video())
	p.mu.Unlock()
	if !p.s.steadyAllowedFor(ss, true) {
		p.mu.Lock()
		p.steadyBusy, p.steadyRetryAt = false, time.Now().Add(steadyRetry)
		p.mu.Unlock()
		return
	}
	rate := p.tl.copiedRate()
	go func() {
		feed, err := p.s.steadyHandoffFrom(ctx, ss, &info, sourcePosition{}, rate)
		if err == nil {
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = feed.Ready(rctx)
			cancel()
			if err != nil {
				feed.Close()
			}
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.steadyBusy = false
		if err != nil || p.closed {
			if err == nil {
				feed.Close()
			} else if !errors.Is(err, context.Canceled) {
				p.steadyRetryAt = time.Now().Add(steadyRetry)
				p.log.Info("owned relay stays Direct; Steady declined the hand-off", Diagnose("steady_handoff", err).LogAttrs()...)
			}
			return
		}
		p.offerSteadyLocked(feed, class)
	}()
}

var errSilentReplacement = errors.New("livetv: replacement received pictures but encoded none")

// step asks the producer once for new segments. A new encoder answers at its
// first one, or after 30 s without any, and the run loop would not see a ready
// Steady feed before that: the feed ends this wait.
func (p *relayProducer) step(ctx context.Context, in *hlsIngest) (bool, error) {
	wait, end := context.WithCancel(ctx)
	defer end()
	p.mu.Lock()
	if p.steadyReady != nil && p.steadyDueLocked() {
		p.mu.Unlock()
		return false, nil
	}
	// A replacement's playlist can block longer than the viewer's
	// supply of media. Look at what the encoder was actually given
	// before treating an empty playlist as a dead converter.
	report, reports := p.hls.(interface{ Progress() transcode.Progress })
	check := reports && !p.openedMedia && !p.retriedEncoder && p.steady == nil &&
		p.dec.EncodesVideo(p.info) && p.tl.started()
	from, cut := p.inputFrom, p.cut
	p.endWait = end
	p.mu.Unlock()
	// Once frames appear, let the normal playlist wait finish. Repeated
	// early returns would expose a slow encoder to the no-segment watchdog.
	check = check && report.Progress().Frame == 0
	if check {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(wait, max(relayStartWait, 2*cut))
		defer cancel()
	}
	progress, err := in.step(wait)
	p.mu.Lock()
	p.endWait = nil
	p.mu.Unlock()
	if wait.Err() != nil && ctx.Err() == nil {
		err = nil // the wait ended, not the producer
		if check && !progress && errors.Is(wait.Err(), context.DeadlineExceeded) {
			media, first := p.s.inputGiven(p.inputSession())(from)
			if media >= cut && !first.IsZero() && time.Since(first) >= cut && report.Progress().Frame == 0 {
				err = errSilentReplacement
			}
		}
	}
	return progress, err
}

// offerSteadyLocked leaves a ready feed to the run loop.
func (p *relayProducer) offerSteadyLocked(feed SteadyFeed, class string) {
	p.steadyReady, p.steadyClass = feed, class
	if !p.steadyLesser {
		p.endWaitLocked()
		return
	}
	go func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			p.mu.Lock()
			waits := p.steadyReady == feed && !p.openedMedia
			if waits && p.steadyDueLocked() {
				p.endWaitLocked()
				waits = false
			}
			p.mu.Unlock()
			if !waits {
				return
			}
			<-tick.C
		}
	}()
}

// steadyDueLocked reports that a ready feed goes before the producer, which has
// brought nothing yet. A feed with a smaller picture leaves the producer the
// time until the viewer has nothing left to see.
func (p *relayProducer) steadyDueLocked() bool {
	return !p.openedMedia && (!p.steadyLesser || p.tl.onSlate())
}

func (p *relayProducer) endWaitLocked() {
	if p.endWait != nil && !p.openedMedia {
		p.endWait()
	}
}

// takeSteady splices a ready Steady feed in as the producer (run loop only).
// If the feed has ended meanwhile, the producer stays. It stays as well if it
// brings a larger picture than the feed.
func (p *relayProducer) takeSteady(ctx context.Context) bool {
	p.mu.Lock()
	ready := p.steadyReady
	unwanted := ready != nil && p.steadyLesser && p.openedMedia
	early := ready != nil && p.steadyLesser && !p.steadyDueLocked()
	if unwanted {
		p.steadyReady = nil
	}
	p.mu.Unlock()
	if unwanted {
		ready.Close()
	}
	if ready == nil || early {
		return false
	}
	if _, err := ready.Playlist(ctx); err != nil {
		p.mu.Lock()
		if p.steadyReady == nil { // closed with the producer
			p.mu.Unlock()
			return false
		}
		p.steadyReady, p.steadyRetryAt = nil, time.Now().Add(steadyRetry)
		p.mu.Unlock()
		ready.Close()
		if ctx.Err() == nil {
			p.log.Info("owned relay stays Direct; Steady ended before the hand-off", Diagnose("steady_handoff", err).LogAttrs()...)
		}
		return false
	}
	p.mu.Lock()
	feed, class := p.steadyReady, p.steadyClass
	p.steadyReady = nil
	if feed == nil || p.closed {
		p.mu.Unlock()
		if feed != nil {
			feed.Close()
		}
		return false
	}
	old, oldCancel := p.hls, p.cancel
	hedge, overlap := p.hedge, p.overlap
	p.hls, p.cancel, p.hedge, p.overlap = nil, nil, nil, nil
	trial := p.damageTrial
	p.damageTrial = nil
	p.steady = feed
	if f, ok := feed.(*steadyFeed); ok {
		p.providerFeed.Store(f)
	}
	p.escalated = true
	p.dec.VideoCopy, p.dec.Container = false, transcode.ContainerMPEGTS
	p.startedAt = time.Now()
	p.ingest.rebase(&steadyOrigin{feed: feed})
	p.tl.splice(true)
	p.mu.Unlock()
	if oldCancel != nil {
		oldCancel()
	}
	if old != nil {
		old.Close()
	}
	hedge.close()
	overlap.close()
	trial.end()
	p.log.Warn("owned relay handed off to Steady", "evidence", class)
	return true
}

// steadyOrigin reads a Steady hand-off feed as an ingest origin.
type steadyOrigin struct{ feed SteadyFeed }

func (o *steadyOrigin) label() string { return "steady" }

func (o *steadyOrigin) media(ctx context.Context) ([]byte, *url.URL, error) {
	b, err := o.feed.Playlist(ctx)
	if err != nil {
		return nil, nil, err
	}
	return b, nil, nil
}

func (o *steadyOrigin) get(ctx context.Context, uri string, _, _ int64) ([]byte, error) {
	name := uri
	if u, err := url.Parse(uri); err == nil {
		name = u.Path
	}
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	n, ok := transcode.ParseSegmentName(name)
	if !ok {
		v, err := strconv.ParseInt(strings.TrimSuffix(name, ".ts"), 10, 64)
		if err != nil {
			return nil, err
		}
		return o.feed.Segment(ctx, v)
	}
	return o.feed.Segment(ctx, int64(n))
}

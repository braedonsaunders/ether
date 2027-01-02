package livetv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// ownedTimeline is the live playlist a client actually reads on the Direct
// paths (HLS passthrough and relay). Ether, not the provider or ffmpeg, owns
// its media sequence, discontinuity sequence and program date-time, so any
// recovery (refetch, re-resolution, a backup source, a producer switch, a
// slate) is spliced into one continuous playlist and the client never has to
// switch streams.
//
// The client contract it enforces: a new segment appears within about one
// target duration. Producers ingest segments; the timeline publishes them at
// real-time pace from an optional reserve (a server-side buffer of
// already-fetched provider segments). When nothing is ready it publishes
// pre-encoded slate: about a quarter target duration after a segment is due
// if the provider went silent, and only after lateSegmentTargets while it
// keeps sending.
type ownedTimeline struct {
	hasA53Captions bool // caption packets observed in the actual HLS output
	label          string
	log            *slog.Logger
	now            func() time.Time
	reserve        time.Duration // media held back behind the source's edge
	slates         func(slateProfile) *slateClip
	// These callbacks read snapshots without waiting on the producer.
	inputHealth func() (UpstreamHealth, bool)
	producing   func() bool
	// An encoded native relay can stop cutting media while transport
	// packets keep arriving. Protect the player's playlist reload deadline.
	guardOutputDeadline bool
	// Relay recovery must finish within a tune budget after media runs out.
	stopRecovery   context.CancelFunc
	recoverySince  time.Time
	lastRetry      time.Time  // start of the latest reopen since the last picture
	recoveryFailed *TuneError // retained after the producer shuts down

	passthroughOutputDeadline bool

	mu                 sync.Mutex
	changingProducer   bool
	copyOutputDeadline bool
	leavesStill        atomic.Bool   // see leavesStillPlaylist
	holdCopyCut        bool          // pace holds while an exact fMP4 copy cut is carried into the encoder
	target             time.Duration // fixed at the first publication
	movedAt            time.Time     // when a late segment last let the playlist move without one
	windowSpan         time.Duration
	dvrWindow          time.Duration
	dvr                *transcode.LiveDVRStore
	startBehind        time.Duration
	targetFloor        time.Duration
	startSegs          int   // segments the first playlist waits for
	startBurstSegments int   // include these when already available at first publication
	openingDemand      int64 // publish this many ready cuts without steady-state pacing
	// startMedia, when set, also starts the first playlist once that much
	// media is in hand (a real-time producer's long first segment).
	startMedia time.Duration
	// startPair, when set, is the length from which one segment does not begin
	// the first playlist alone, if the next one can come within startWait.
	startPair time.Duration
	// startPairEnd, when set, is when that wait ends for the app's sake.
	startPairEnd time.Time
	// startHold, when set, is how much media the first playlist holds, unless
	// startWait or startHoldEnd comes first.
	startHold    time.Duration
	startHoldEnd time.Time
	// look is how often the app of an Apple player asks for the list (the target when
	// 0), looked when it last did, foundNew whether that look showed it anything new, and
	// crowded when two looks last came too close together to be one app's.
	look                   time.Duration
	looked, crowded        time.Time
	foundNew               bool
	steadySince, lastBytes time.Time
	fetchedDur             time.Duration
	fetchedUntil           time.Duration // media end of the newest cut fetched by an HLS reader
	fetchedAt              time.Time
	// startMinMedia, when set, requires the first playlist to hold both
	// startSegs segments and at least max(startMinMedia, ~2*target) of
	// media (within startWait) so a player does not stall on a single short
	// opening segment.
	startMinMedia time.Duration
	// startWait, when set, bounds how long first publication waits after
	// firstAt for the startup threshold before publishing what exists.
	// Zero keeps the short passthrough grace (<= ownedTick).
	startWait time.Duration
	// startAheadSegs, when set, is how many segments the first playlist
	// waits for while the producer runs ahead of real time (it is racing
	// through the input's backlog, so they are moments away). Chrome's own
	// HLS player fails a live playlist that first lists fewer than three.
	startAheadSegs int
	producerAt     time.Time // when the current producer started (startAheadSegs)
	// handOver, set for a copy, is how much media the app is to have in hand:
	// pieces are not held back while it has less. Zero paces every piece.
	handOver time.Duration
	// startPieces is how many whole pieces of the first playlist the provider has
	// already handed over; they are cut within moments.
	startPieces int
	hand        time.Duration // media published and not played yet, at handAt
	handAt      time.Time
	// rebaseMedia, set for Ether's own producers (the relay), rewrites each
	// published fMP4 segment's decode times so its media time is its place
	// on the session clock (seg.start, the plan's windowStartSeconds): a
	// relay whose opening cut was dropped, or a producer or slate spliced
	// in later, starts its media where the playlist says. Passthrough
	// keeps the first clear span intact and carries its clock across
	// later joins. Encrypted media and source buffers stay untouched.
	rebaseMedia  bool
	spanShift    map[uint32]int64 // the current span's per-track tfdt delta
	passOrigin   *float64         // first clear passthrough decode time relative to the session
	spanMeasured bool             // spanShift was measured for the current span

	firstAt      time.Time // first ingest, bounds the startup wait
	lastIngestAt time.Time // newest media received, including the reserve
	inputFailed  bool      // the producer observed a terminal error
	window       []*ownedSegment
	history      []*ownedSegment // slid out of the playlist, still served briefly
	pending      []*ownedSegment // ingested, not yet published: the reserve
	resources    map[string]ownedResource
	nextSeq      int64
	discSeq      int64
	joinedSeq    int64         // of discSeq, the joins on a continuous TS clock
	lastAt       time.Time     // scheduled publication time of the newest segment
	lastDur      time.Duration // its duration
	elapsed      time.Duration // end of the newest published segment
	lastPDT      time.Time
	format       mediaFormat // newest published media format
	mapRes       string      // newest published media init section
	hint         slateProfile
	needDisc     bool // the next media segment starts a new span
	heldPicture  *slateClip
	holdChecked  bool // attempt extraction only once for each published source cut
	slating      int  // consecutive slate segments in the current run
	tsCC         map[uint16]byte
	tsTicks      int64 // TS offset for the current span
	notify       chan struct{}
	inflight     bool // a producer is fetching a segment it has seen listed
	closed       bool
	err          error

	// Evidence, reported in logs and diagnostics.
	slateSegments int
	slateRuns     int // slate episodes (each starts with a discontinuity)
	slateTime     time.Duration
	codecSplices  int
	spans         int

	// Immutable DASH timeline anchors for fMP4 owned sessions.
	dashOrigin time.Time
	dashSpans  map[int]*ownedDashSpan
}

type ownedDashSpan struct {
	id        int
	start     time.Duration
	mapRes    string
	tracks    []transcode.DASHTrack
	originSec float64
}

type ownedDashPeriod struct {
	id        int
	start     time.Duration
	mapRes    string
	tracks    []transcode.DASHTrack
	originSec float64
	segs      []ownedSegment
}

type ownedSegment struct {
	seq        int64
	span       int
	start      time.Duration // exact cumulative session time, independent of PDT
	dur        time.Duration
	rebase     bool // locally remuxed after a passthrough handoff
	disc       bool
	joinedTS   bool // this splice carries the preceding TS clock and counters
	pdt        time.Time
	data       []byte
	disk       *transcode.LiveDVRFile
	trackTimes []ownedTrackTime
	ext        string // "ts" or "m4s"
	mapRes     string // owned resource holding the init section; "" none
	key        ownedKey
	format     mediaFormat
	slate      bool
	origin     string // producer label, for logs
}

type ownedTrackTime struct {
	id         uint32
	start, dur int64
}

func (seg *ownedSegment) trackTime(tr transcode.DASHTrack) (start, dur int64, ok bool) {
	if seg.data != nil {
		return transcode.FMP4TrackSpan(seg.data, tr.ID, tr.DefaultDuration, tr.EditShift)
	}
	for _, span := range seg.trackTimes {
		if span.id == tr.ID {
			return span.start, span.dur, true
		}
	}
	return 0, 0, false
}

// ownedKey is an AES-128/SAMPLE-AES key proxied for one span. The IV is
// always explicit: Ether renumbers segments, so the provider's implicit
// sequence-number IV would no longer match.
type ownedKey struct {
	method, res, iv, format, versions string
}

type ownedResource struct {
	data  []byte
	ctype string
}

const (
	ownedWindowSpan = 24 * time.Second
	ownedMinWindow  = 6
	ownedHistory    = 4
	ownedTick       = 100 * time.Millisecond
)

func newOwnedTimeline(label string, log *slog.Logger, now func() time.Time, reserve time.Duration, slates func(slateProfile) *slateClip) *ownedTimeline {
	if now == nil {
		now = time.Now
	}
	return &ownedTimeline{label: label, log: log, now: now, reserve: max(reserve, 0), slates: slates, startSegs: 1,
		resources: map[string]ownedResource{}, notify: make(chan struct{})}
}

// run publishes on schedule until ctx ends.
func (t *ownedTimeline) run(ctx context.Context) {
	if t.dvr != nil {
		defer t.dvr.Close()
	}
	tick := time.NewTicker(ownedTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.mu.Lock()
			t.closed = true
			if t.err == nil {
				t.err = core.ErrNotFound
			}
			t.wakeLocked()
			slate, codec, spans, slateTime := t.slateSegments, t.codecSplices, t.spans, t.slateTime
			t.mu.Unlock()
			t.log.Info("owned live timeline closed", "slate_segments", slate, "slate_seconds", slateTime.Seconds(), "codec_splices", codec, "spans", spans)
			return
		case <-tick.C:
			started := time.Now()
			t.mu.Lock()
			t.tickLocked(t.now())
			t.mu.Unlock()
			if took := time.Since(started); took > 250*time.Millisecond {
				t.log.Warn("owned live timeline tick was slow", "took", took)
			}
		}
	}
}

func (t *ownedTimeline) wakeLocked() {
	close(t.notify)
	t.notify = make(chan struct{})
}

// producerStarted notes when the producer feeding the first playlist
// started, so a backlog burst can be told from real-time arrival.
func (t *ownedTimeline) producerStarted(at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.window) == 0 {
		t.producerAt = at
	}
}

// Keep publishing queued media during a planned handoff. If the queue
// runs out, cover the playlist's reload deadline until new media arrives.
func (t *ownedTimeline) producerChanging() {
	t.mu.Lock()
	t.changingProducer = true
	t.mu.Unlock()
	t.warmSlate()
}

func (t *ownedTimeline) setRelayOutputDeadline(guardEncoded, copyVideo, holdCopyCut bool) {
	t.mu.Lock()
	// A relay that starts in copy mode can begin encoding mid-session.
	// Keep the deadline after its first cut clears changingProducer and
	// preserve the coverage of timelines inherited from passthrough.
	t.guardOutputDeadline = t.guardOutputDeadline || guardEncoded
	t.copyOutputDeadline = copyVideo
	t.holdCopyCut = holdCopyCut
	t.mu.Unlock()
}

func (t *ownedTimeline) endPassthroughDeadline() {
	t.mu.Lock()
	t.passthroughOutputDeadline = false
	t.mu.Unlock()
}

// expectStart sets how many segments the first playlist should carry
// (segs > 0) and raises the floor of the target duration (the source's own
// target). Both are fixed once anything is published: the target duration
// never changes mid-session.
func (t *ownedTimeline) expectStart(segs int, floor time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.window) > 0 {
		return
	}
	if segs > 0 {
		t.startSegs = segs
	}
	t.targetFloor = max(t.targetFloor, floor)
	t.tickLocked(t.now())
}

func (t *ownedTimeline) setHint(p slateProfile) {
	t.mu.Lock()
	t.hint = p
	t.mu.Unlock()
}

func (t *ownedTimeline) addResource(name string, data []byte, ctype string) {
	t.mu.Lock()
	if _, ok := t.resources[name]; !ok {
		t.resources[name] = ownedResource{data: data, ctype: ctype}
	}
	t.mu.Unlock()
}

func (t *ownedTimeline) hasResource(name string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.resources[name]
	return ok
}

// ingest queues a fetched segment. A producer sets disc for source
// discontinuities, gaps and source changes; codec changes are detected here.
func (t *ownedTimeline) ingest(seg *ownedSegment) {
	t.ingestBatch([]*ownedSegment{seg})
}

func (t *ownedTimeline) ingestBatch(segments []*ownedSegment) {
	if len(segments) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	now := t.now()
	t.lastIngestAt = now
	t.inputFailed = false
	t.changingProducer = false
	t.holdCopyCut = t.holdCopyCut && t.copyOutputDeadline
	if t.firstAt.IsZero() {
		t.firstAt = now
	}
	if !t.hasA53Captions {
		for _, seg := range segments {
			if seg.key.method == "" && a53CaptionPackets(seg.data) {
				t.hasA53Captions = true
				break
			}
		}
	}
	t.pending = append(t.pending, segments...)
	t.tickLocked(now)
}

// splice marks the next ingested media as a new span (producer switch,
// source change). It also drops queued media from the previous producer
// when discard is set: content from a failed source must not air after
// content from its replacement.
func (t *ownedTimeline) splice(discard bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if discard {
		t.pending = nil
		if len(t.window) == 0 {
			t.firstAt = time.Time{}
		}
	}
	t.needDisc = true
}

// setInflight tells the deadline that the next segment is being fetched.
func (t *ownedTimeline) setInflight(v bool) {
	t.mu.Lock()
	t.inflight = v
	t.mu.Unlock()
}

// depth is the media time ingested but not yet published.
func (t *ownedTimeline) depth() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.depthLocked()
}

func (t *ownedTimeline) depthLocked() time.Duration {
	var d time.Duration
	for _, s := range t.pending {
		d += s.dur
	}
	return d
}

// codecSpliceCount is how many unannounced format changes were marked.
func (t *ownedTimeline) codecSpliceCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.codecSplices
}

// tsOnly reports a timeline of transport stream media (no init sections), so
// a TS producer can follow it behind a discontinuity.
func (t *ownedTimeline) tsOnly() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.mapRes == "" || strings.HasPrefix(t.mapRes, "slate-")
}

// The probe cache only holds video. For radio use the program map
// already read from the published transport stream.
func (t *ownedTimeline) audioOnly() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.format.known && t.format.video == "" && !t.format.unparsedVideo && len(t.format.audio) > 0
}

// onSlate reports that the reconnect screen stands, for want of media.
func (t *ownedTimeline) onSlate() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.slating > 0
}

// slateRunCount is how many slate episodes the timeline has published.
func (t *ownedTimeline) slateRunCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.slateRuns
}

// lastSegmentDuration is the duration of the newest published segment.
func (t *ownedTimeline) lastSegmentDuration() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastDur
}

func (t *ownedTimeline) targetDuration() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.target
}

// started reports that the first playlist has been published.
func (t *ownedTimeline) started() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.window) > 0
}

// hasPending reports whether at least one segment has been ingested and is
// still awaiting first publication.
func (t *ownedTimeline) hasPending() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.window) == 0 && len(t.pending) > 0
}

// startWaitRemaining returns how much of the timeline's bounded startup wait
// remains after firstAt, or 0 when nothing is pending.
func (t *ownedTimeline) startWaitRemaining() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.window) > 0 || len(t.pending) == 0 || t.firstAt.IsZero() {
		return 0
	}
	if rem := t.startWaitLocked() - t.now().Sub(t.firstAt); rem > 0 {
		return rem
	}
	return 0
}

// segmentHLSTarget accounts for the playlist's millisecond precision before
// rounding to whole seconds. For example, 3.4996 prints as 3.500 and needs a target of 4.
func segmentHLSTarget(d time.Duration) time.Duration {
	return d.Round(time.Millisecond).Round(time.Second)
}

// fitRelayCut reserves the opening floor under the publication lock. The
// timeline may publish its existing cuts before the accepted cut is queued.
func (t *ownedTimeline) fitRelayCut(d, cadence time.Duration) (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	required := segmentHLSTarget(d)
	if d >= historyKeyframeGap || max(t.target, t.targetFloor) >= historyKeyframeGap {
		// Long-GOP relay cuts need the full measured duration to fit.
		// In particular, a nominal 8 s GOP can mux as 8.008 s.
		required = time.Duration(math.Ceil(d.Seconds())) * time.Second
	}
	if t.target == 0 {
		t.targetFloor = max(t.targetFloor, required, segmentHLSTarget(cadence))
		return 0, true
	}
	// The target is fixed now. What counts is the player's own rule, a length
	// rounded to whole seconds: 4.044 s is allowed under a target of 4.
	return t.target, segmentHLSTarget(d) <= t.target
}

func (t *ownedTimeline) projectedTargetLocked() time.Duration {
	target := time.Duration(max(math.Ceil(t.targetFloor.Seconds()-0.001), 1)) * time.Second
	for _, s := range t.pending {
		target = max(target, segmentHLSTarget(s.dur))
	}
	return target
}

func (t *ownedTimeline) startWaitLocked() time.Duration {
	if t.startWait > 0 {
		return t.startWait
	}
	return min(ownedTick, t.targetFloor/4)
}

func (t *ownedTimeline) fail(err error) {
	t.mu.Lock()
	if t.err == nil {
		t.err = err
	}
	t.wakeLocked()
	t.mu.Unlock()
}

// lateSegmentTargets is how many target durations the playlist may stand
// still while the provider keeps sending. ExoPlayer gives a playlist up
// after 3.5 of them.
const lateSegmentTargets = 3

// lateListKeeps is how many segments stay listed while a copy's next one is late.
const lateListKeeps = 3

// leavesStillPlaylist reports a player that gives a live playlist up when a
// segment is longer than promised or fails to come: Apple's. An iPhone never
// asked for a segment of five seconds under a target of two: iOS refuses the
// playlist as soon as one is listed. Such a player gets the reconnect screen
// first, and never a segment that rounds above the target.
func leavesStillPlaylist(caps core.ClientCaps) bool {
	return caps.NativeBrowserLiveHLS || caps.AppleBrowserHLS || transcode.AppleClient(caps)
}

func (t *ownedTimeline) tickLocked(now time.Time) {
	if t.closed || t.recoveryFailed != nil {
		return
	}
	var health UpstreamHealth
	var haveHealth bool
	if t.inputHealth != nil && t.slates != nil {
		health, haveHealth = t.inputHealth()
		if haveHealth && t.copyOutputDeadline && health.Kind == "ts" {
			t.observeBytesLocked(now.Add(-health.DataAge))
		}
	}
	changed := false
	if len(t.window) == 0 {
		if len(t.pending) == 0 {
			return
		}
		depth := t.depthLocked()
		projTarget := t.projectedTargetLocked()
		var minMedia time.Duration
		var enough bool
		if t.startMinMedia > 0 {
			// Hold the first client-visible publication until the timeline
			// holds enough media to start and keep playing: at least
			// startSegs segments AND ~2x target duration (with a 5% rounding
			// margin for fractional frame rates), or a single long opening
			// segment that already covers startMedia (e.g. a 4 s GOP stream).
			minMedia = max(t.startMinMedia, 2*projTarget)
			enough = len(t.pending) >= t.startSegs && depth >= minMedia*19/20 ||
				t.startMedia > 0 && depth >= t.startMedia*19/20 && depth >= projTarget*19/20
		} else {
			// Prefer the start segments, or the media they stand for (a long
			// first segment), but release a short backlog after at most one tick.
			// The first playlist has a half-target response deadline: AVPlayer
			// can hang permanently if it waits a whole target. Leave room for
			// ingest and the next publication tick, even with a one-second target.
			enough = len(t.pending) >= t.startSegs || t.startMedia > 0 && depth >= t.startMedia
		}
		if t.startPair > 0 && len(t.pending) == 1 && depth >= t.startPair*19/20 && depth < t.startWaitLocked() &&
			(t.startPairEnd.IsZero() || now.Before(t.startPairEnd)) {
			// A player asks again after the target, just when it has
			// played this one. The next is then only just there, or not.
			enough = false
		}
		if depth < t.startHold && (t.startHoldEnd.IsZero() || now.Before(t.startHoldEnd)) {
			enough = false
		}
		if len(t.pending) < min(t.startPieces, browserOpeningSegments) && now.Sub(t.firstAt) < startPiecesWait {
			// An app asks again only after the target. What is there already
			// belongs in the first list, or it has nothing to play until then.
			enough = false
		}
		// A producer still ahead of real time is racing through the
		// backlog: its next segments are moments away, so the first
		// playlist lists startAheadSegs. It waits only while ahead, never
		// past where a real-time start would be.
		ahead := t.startAheadSegs > 0 && !t.producerAt.IsZero() && depth-now.Sub(t.producerAt) >= projTarget/2
		if enough && ahead && len(t.pending) < t.startAheadSegs {
			enough = false
		}
		if !enough && now.Sub(t.firstAt) < max(t.startWaitLocked(), t.startPiecesWaitLocked()) {
			return
		}
		t.target = projTarget
		// The first playlist carries at least startSegs segments and enough
		// media to cover minMedia; any further backlog stays pending as the
		// reserve.
		n := min(max(t.startSegs, t.startBurstSegments), len(t.pending))
		if ahead {
			n = min(max(n, t.startAheadSegs), len(t.pending))
		}
		var burst time.Duration
		for _, s := range t.pending[:n] {
			burst += s.dur
		}
		if need := max(minMedia*19/20, t.startHold); need > 0 {
			for n < len(t.pending) && burst < need {
				burst += t.pending[n].dur
				n++
			}
		}
		// Apple holds us to the first target. Allow one missed keyframe
		// only when the reader and the first list already cover that reload.
		// Never wait for extra cuts or raise a published target.
		if t.leavesStill.Load() && t.copyOutputDeadline && t.startPieces >= 2 && n >= 3 {
			piece := min(t.pending[0].dur, t.pending[1].dur, t.pending[2].dur)
			doubled := segmentHLSTarget(2 * piece)
			if doubled <= relayCopyTargetLimit && burst >= doubled+lookMargin {
				t.target = max(t.target, doubled)
			}
		}
		t.lastPDT = now.Add(-burst)
		if t.startHold > 0 && t.startBehind > 0 {
			// An app that begins where the list says is to play all that was waited for.
			t.startBehind = max(t.startBehind, burst)
		}
		for i := 0; i < n; i++ {
			t.publishLocked(t.pending[0], now)
			t.pending = t.pending[1:]
		}
		t.lastAt = now
		changed = true
		t.log.Info("owned live timeline started", "segments", n, "media", burst, "start_wait", now.Sub(t.firstAt), "target", t.target, "reserve_depth", t.depthLocked(), "reserve_target", t.reserve, "format", t.format.String())
	}
	for len(t.pending) > 0 {
		head := t.pending[0]
		// Real-time pacing, but the playlist advances at least once a
		// target: a long segment (a copy cut late across a timestamp jump)
		// must not hold the next one back for its whole length.
		due := t.lastAt.Add(t.nextDueLocked())
		excess := t.depthLocked()-head.dur >= t.reserve+t.target
		short := t.inHandLocked(now) < t.handOver
		// Publish the returning key picture immediately. Its media clock
		// still follows the full hold already sent to the player.
		resuming := t.slating > 0 && t.heldPicture != nil
		if !resuming && t.nextSeq >= t.openingDemand && t.reserve > 0 && now.Before(due) && !excess && !short {
			break
		}
		at := due
		if now.Sub(due) > 500*time.Millisecond || now.Before(due) {
			at = now
		}
		t.publishLocked(head, at)
		t.pending = t.pending[1:]
		changed = true
	}
	if t.stopRecovery != nil {
		switch {
		case len(t.pending) > 0:
			t.recoverySince = time.Time{}
		case t.recoverySince.IsZero() && !now.Before(t.lastAt.Add(t.nextDueLocked())):
			t.recoverySince = now
		case !t.recoverySince.IsZero() && t.silenceExpiredLocked(now):
			t.endSilentLocked()
			return
		}
	}
	if len(t.pending) == 0 && t.slates != nil {
		// Playlist sources have no persistent socket. Use the last new
		// media received unless the producer has transport health.
		quiet := now.Sub(t.lastIngestAt) >= 2*t.target
		sending, encoderOnly := !quiet, false
		if haveHealth {
			quiet = liveInputOutage(health, t.target)
			sending = !quiet && !health.Stalled
			// The producer also ends when Ether's own encoder stops.
			encoderOnly = sending
		}
		elapsed := now.Sub(t.lastAt)
		inputFailed := t.inputFailed
		outputLate := (t.guardOutputDeadline || t.changingProducer) && (t.slating > 0 || elapsed >= 5*t.target/4)
		outputLate = outputLate || t.passthroughOutputDeadline && (t.slating > 0 || elapsed >= t.target+passthroughCutGrace)
		outputLate = outputLate || t.copyOutputDeadline && (t.slating > 0 || elapsed >= t.target+250*time.Millisecond)
		if t.holdCopyCut {
			// A long GOP or its handoff can run past one short hold.
			// Recheck at the playlist deadline before inserting another.
			outputLate = elapsed >= t.target+250*time.Millisecond
		}
		await := max(lateSegmentTargets*t.target, t.lastDur+t.target)
		if t.leavesStill.Load() {
			await = 5 * t.target / 4 // the longest segment it takes is in by then
			if sending && t.lookCanWaitLocked(now) {
				await = max(await, elapsed+1)
			}
		}
		if sending && t.slating == 0 && t.copyOutputDeadline && !t.leavesStill.Load() && elapsed < copyCutWait {
			// A copy is cut where the provider has a full picture, so this segment may
			// take as long as a copied one can last. The player waits for it as long as
			// the playlist moves, and to it one segment less at the front is a move.
			moved := later(t.lastAt, t.movedAt)
			if len(t.window) > lateListKeeps && lateSegmentTargets*t.target < copyCutWait && now.Sub(moved) >= 5*t.target/2 {
				t.unlistOldestLocked()
				t.movedAt, moved = now, now
				changed = true
			}
			await = max(await, min(copyCutWait, moved.Sub(t.lastAt)+lateSegmentTargets*t.target))
		}
		if sending && t.slating == 0 && elapsed < await {
			// The provider is still sending, so the next segment is only
			// late. A player waits for it. Slate changes the picture
			// format twice, and some players never show a picture again.
			// A segment longer than the target gives it more to play.
			outputLate = false
			inputFailed = inputFailed && !encoderOnly
		}
		if t.slating == 0 && elapsed < await && t.handOver > 0 && t.inHandLocked(now) > t.target {
			// The app was given its pieces ahead and still plays them. The
			// provider may well be back before they are through.
			quiet, inputFailed, outputLate = false, false, false
		}
		veto := t.slating == 0 && !t.leavesStill.Load() && t.listsHEVCLocked()
		if veto && t.copyOutputDeadline && !t.holdChecked && len(t.window) > 0 &&
			(quiet || inputFailed || outputLate) && elapsed >= t.nextDueLocked() {
			t.prepareHoldLocked()
		}
		if veto && t.heldPicture == nil {
			// A weak box's HEVC decoder stands still for good after the reconnect
			// screen, while its player goes on fetching. So the last picture stays as
			// long as the playlist can still move. After that the channel ends, and
			// the app starts it anew with a new decoder.
			moved := later(t.lastAt, t.movedAt)
			usedUp := now.Sub(moved) >= lateSegmentTargets*t.target
			if len(t.window) > lateListKeeps && now.Sub(moved) >= 5*t.target/2 {
				t.unlistOldestLocked()
				t.movedAt = now
				changed, usedUp = true, false
			} else if usedUp && t.stopRecovery != nil && !sending && !t.recoverySince.IsZero() &&
				now.Sub(t.recoverySince) >= iptvStartMax {
				t.endSilentLocked()
				return
			}
			if !usedUp || t.stopRecovery != nil {
				quiet, inputFailed, outputLate = false, false, false
			}
			// A provider's own playlist has no such end: a new start would find
			// the same segments. The reconnect screen stands until it is back.
		}
		for (inputFailed || quiet || outputLate) && !now.Before(t.lastAt.Add(t.nextDueLocked())) {
			if !t.publishSlateLocked() {
				break
			}
			changed = true
		}
	}
	if changed {
		t.wakeLocked()
	}
}

// lookMargin is how long before an app's look the list is made ready for it.
const lookMargin = 500 * time.Millisecond

// lookCanWaitLocked says that a reconnect screen listed now would be too early: the app
// looks again only later, or will find something new and has picture until the look after.
// It leaves a list in which it finds nothing new.
func (t *ownedTimeline) lookCanWaitLocked(now time.Time) bool {
	every := max(t.look, t.target)
	// An app that found nothing new gives up soon, and looks again before its time.
	if !t.foundNew || !t.crowded.IsZero() && now.Sub(t.crowded) < 2*every {
		return false
	}
	next := t.looked.Add(every - lookMargin)
	if now.Before(next) {
		return true
	}
	return t.lastAt.After(t.looked) && t.inHandLocked(now) > every+lookMargin
}

// startPiecesWait bounds the wait for pieces that only have to be cut, in case the
// copy cuts them otherwise than expected.
const startPiecesWait = time.Second

func (t *ownedTimeline) startPiecesWaitLocked() time.Duration {
	if t.startPieces > 1 {
		return startPiecesWait
	}
	return 0
}

// setHandOver says how much media the app is to have in hand, and how many whole
// pieces of the first playlist are only waiting to be cut.
func (t *ownedTimeline) setHandOver(d time.Duration, pieces int) {
	t.mu.Lock()
	t.handOver, t.startPieces = d, pieces
	t.mu.Unlock()
}

// inHandLocked is the media the app has been offered and cannot have played yet.
func (t *ownedTimeline) inHandLocked(now time.Time) time.Duration {
	return max(0, t.hand-max(0, now.Sub(t.handAt)))
}

// expectedTarget is the target duration, or what it will be as far as is known.
func (t *ownedTimeline) expectedTarget() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.target > 0 {
		return t.target
	}
	return t.projectedTargetLocked()
}

// silentChannelEnd is how long a channel that had a picture may go without one.
// The reconnect screen stands meanwhile and the inputs are asked again and again.
const silentChannelEnd = 5 * time.Minute

// Give the last reopen the same time to produce a complete piece as a
// tune. Never keep a producer that sends bytes but no pictures indefinitely.
func (t *ownedTimeline) silenceExpiredLocked(now time.Time) bool {
	silence := now.Sub(t.recoverySince)
	if silence < silentChannelEnd {
		return false
	}
	if !t.lastRetry.IsZero() {
		deadline := t.recoverySince.Add(silentChannelEnd)
		if t.lastRetry.Before(deadline) {
			return silence >= silentChannelEnd+openingRest+iptvStartMax
		}
		return now.Sub(t.lastRetry) >= iptvStartMax || silence >= silentChannelEnd+openingRest+iptvStartMax
	}
	if silence >= silentChannelEnd+iptvStartMax {
		return true
	}
	if t.inputHealth != nil {
		if h, ok := t.inputHealth(); ok && h.Reconnects > 0 && h.Connected && !liveInputOutage(h, t.target) {
			return false
		}
	}
	return true
}

func (t *ownedTimeline) lastRetryDue() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastRetry.IsZero() || t.recoverySince.IsZero() || t.now().Sub(t.recoverySince) < silentChannelEnd || !t.lastRetry.Before(t.recoverySince.Add(silentChannelEnd)) {
		return false
	}
	if t.inputHealth != nil {
		if h, ok := t.inputHealth(); ok && !liveInputOutage(h, t.target) {
			return false
		}
	}
	return true
}

func (t *ownedTimeline) endSilentLocked() {
	t.recoveryFailed = ownedStartError("timeout", context.DeadlineExceeded, nil)
	t.err = t.recoveryFailed
	t.wakeLocked()
	t.stopRecovery()
}

// listsHEVCLocked reports whether the newest picture on the playlist is HEVC.
func (t *ownedTimeline) listsHEVCLocked() bool {
	if t.mapRes != "" {
		return bytes.Contains(t.resources[t.mapRes].data, []byte("hvcC"))
	}
	return t.format.video == "hevc"
}

// silentFor is how long the channel's next picture has been due.
func (t *ownedTimeline) silentFor() time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.recoverySince.IsZero() {
		return 0
	}
	return t.now().Sub(t.recoverySince)
}

func (t *ownedTimeline) noteInputFailure() {
	t.mu.Lock()
	t.inputFailed = true
	t.mu.Unlock()
}

// nextDueLocked is how long after the newest publication the next one is
// due: that segment's length, but never more than the target.
func (t *ownedTimeline) nextDueLocked() time.Duration {
	if t.target > 0 {
		return min(t.lastDur, t.target)
	}
	return t.lastDur
}

func (t *ownedTimeline) relayFailure() *TuneError {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.recoveryFailed
}

// A player may demux TS continuously across HLS discontinuities. A new
// encoder clock can look like a reset or a 33-bit wrap. Keep the tags for
// decoder changes, but join clear cuts to the last published clock.
func (t *ownedTimeline) tsJoinLocked(seg *ownedSegment) (int64, map[uint16]byte) {
	if seg.ext != "ts" || seg.key.method != "" || len(t.window) == 0 || len(seg.data)%tsPacket != 0 {
		return 0, nil
	}
	last := t.window[len(t.window)-1]
	if last.ext != "ts" || last.key.method != "" {
		return 0, nil
	}
	_, previous := dvrTransportPiece(last.data, last.dur, nil, false)
	timing, ok := dvrTSTiming(seg.data, seg.dur)
	if !ok || previous == nil || previous.Video != timing.video {
		return 0, nil
	}
	return timing.shiftAfter(previous, seg.data), previous.Counters
}

func (t *ownedTimeline) publishLocked(seg *ownedSegment, at time.Time) {
	if !seg.slate {
		t.lastRetry = time.Time{}
		t.recoverySince = time.Time{}
	}
	if len(t.window) == 0 && len(t.history) == 0 {
		seg.disc = false
		t.spans = 1
	} else if t.needDisc || t.slating > 0 {
		seg.disc = true
	}
	if !seg.disc && len(t.window) > 0 {
		if formatChanged(t.format, seg.format) {
			seg.disc = true
			t.codecSplices++
			t.log.Warn("owned live timeline marked an unannounced format change", "from", t.format.String(), "to", seg.format.String(), "origin", seg.origin)
		} else if seg.mapRes != "" && t.mapRes != "" && seg.mapRes != t.mapRes {
			seg.disc = true
		}
	}
	if seg.disc {
		t.spans++
	}
	t.needDisc = false
	if t.slating > 0 {
		t.resumeCRALocked(seg)
		t.log.Info("owned live timeline rejoined media", "slate_segments", t.slating, "origin", seg.origin)
	}
	if seg.disc {
		cc := t.tsCC
		t.tsTicks, t.tsCC = 0, nil
		if t.heldPicture != nil && t.heldPicture.ext == "ts" && seg.ext == "ts" && seg.key.method == "" {
			last := t.window[len(t.window)-1]
			prev, havePrev := tsSegmentFirstPTS(last.data)
			here, ok := tsSegmentFirstPTS(seg.data)
			if ok && havePrev {
				t.tsCC = cc
				t.tsTicks = ptsDiff(prev, here) + int64(last.dur.Seconds()*90000+0.5)
			}
		} else {
			t.tsTicks, t.tsCC = t.tsJoinLocked(seg)
		}
	}
	if seg.ext != "ts" || seg.key.method != "" {
		// Never carry a shift across an interval we cannot measure.
		t.tsTicks, t.tsCC = 0, nil
	} else if t.tsCC != nil {
		seg.data = shiftTS(seg.data, t.tsTicks, t.tsCC)
		seg.joinedTS = seg.disc && seg.mapRes == "" && t.mapRes == ""
	}
	t.heldPicture, t.holdChecked = nil, false
	t.slating = 0
	t.format = mergeFormat(t.format, seg.format)
	seg.format = t.format
	t.mapRes = seg.mapRes
	seg.span = t.spans
	t.appendLocked(seg, at)
}

func (t *ownedTimeline) appendLocked(seg *ownedSegment, at time.Time) {
	seg.start = t.elapsed
	t.elapsed += seg.dur
	seg.seq = t.nextSeq
	t.nextSeq++
	if t.heldPicture == nil {
		t.rebaseLocked(seg)
	}
	t.logProducerChangeLocked(seg)
	pdt := t.lastPDT
	if len(t.window) > 0 {
		last := t.window[len(t.window)-1]
		pdt = last.pdt.Add(last.dur)
		// Keep program date-time continuous inside a span; a new span
		// may resynchronise to the wall clock when it has drifted.
		if wall := at.Add(-seg.dur); seg.disc && (pdt.Sub(wall) > 10*time.Second || wall.Sub(pdt) > 10*time.Second) {
			pdt = wall
		}
	}
	seg.pdt = pdt
	t.window = append(t.window, seg)
	t.hand, t.handAt = t.inHandLocked(at)+seg.dur, at
	t.lastAt, t.lastDur = at, seg.dur
	if t.dvr != nil {
		seg.disk = t.dvr.Save(seg.seq, seg.data)
	}
	t.trimWindowLocked()
}

// logProducerChangeLocked puts the two pieces on either side of a change of producer in
// the log, with the first picture time each carries itself.
func (t *ownedTimeline) logProducerChangeLocked(next *ownedSegment) {
	if next.slate || !t.log.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	for i := len(t.window) - 1; i >= 0; i-- {
		last := t.window[i]
		if last.slate {
			continue
		}
		if last.origin != next.origin {
			t.log.Debug("owned live timeline changes producer",
				"last_origin", last.origin, "last_seq", last.seq, "last_first_picture", t.firstPictureLocked(last), "last_duration", last.dur,
				"origin", next.origin, "seq", next.seq, "first_picture", t.firstPictureLocked(next))
		}
		return
	}
}

// firstPictureLocked is the earliest time a piece says it carries; -1 where it can't be read.
func (t *ownedTimeline) firstPictureLocked(seg *ownedSegment) time.Duration {
	if seg.ext == "ts" {
		if pts, ok := tsSegmentFirstPTS(seg.data); ok {
			return time.Duration(pts) * time.Second / tsClockHz
		}
	} else if init, ok := t.resources[seg.mapRes]; ok {
		if at, ok := mp4SegmentStartSeconds(init.data, seg.data); ok {
			return time.Duration(at * float64(time.Second))
		}
	}
	return -1
}

func (t *ownedTimeline) liveSegmentCountLocked() int {
	keep := ownedMinWindow
	if t.target > 0 {
		keep = max(keep, int(math.Ceil(float64(t.playlistWindow())/float64(t.target))))
		// A splice can replace long copy cuts with shorter encoded cuts
		// or slate. Keep enough actual media that sliding the playlist
		// cannot leave less than three target durations (RFC 8216), nor
		// less than the window when segments are shorter than the target.
		for span := max(3*t.target, t.playlistWindow()); keep < len(t.window) && t.elapsed-t.window[len(t.window)-keep].start < span; {
			keep++
		}
	}
	return keep
}

func (t *ownedTimeline) trimWindowLocked() {
	keep := t.liveSegmentCountLocked()
	// Longer cuts can push several segments into disk history at once.
	// Stop at the first segment already released by a previous trim.
	for i := len(t.window) - keep - 1; t.dvr != nil && i >= 0; i-- {
		aged := t.window[i]
		if aged.data == nil {
			break
		}
		// Even a ready file can be evicted before a player fetches the
		// previous playlist. Share one grace allowance with unlisted history.
		if !aged.disk.Ready() {
			t.dvr.DiscardThrough(aged.seq)
		}
		if i >= len(t.window)-keep-ownedHistory {
			continue
		}
		if span := t.dashSpanLocked(aged); span != nil {
			for _, tr := range span.tracks {
				if start, dur, ok := aged.trackTime(tr); ok {
					aged.trackTimes = append(aged.trackTimes, ownedTrackTime{tr.ID, start, dur})
				}
			}
		}
		aged.data = nil
	}
	for len(t.window) > 1 {
		first := t.window[0]
		expired := transcode.LiveDVREvict(len(t.window), keep, first.start+first.dur, t.elapsed, t.dvrWindow)
		unavailable := t.dvr != nil && first.seq < t.dvr.Floor() && len(t.window) > keep
		if !expired && !unavailable {
			break
		}
		t.unlistOldestLocked()
	}
	if t.dvr != nil {
		// Some of the four recent pieces may still be listed for rewind.
		listed := max(0, len(t.window)-keep)
		for i := 0; i < len(t.history) && len(t.history)-i+listed > ownedHistory; i++ {
			t.history[i].data = nil
		}
	}
}

// unlistOldestLocked takes the oldest segment off the playlist. It can still be fetched.
func (t *ownedTimeline) unlistOldestLocked() {
	first := t.window[0]
	t.window[0] = nil
	t.window = t.window[1:]
	if first.disc {
		t.discSeq++
		if first.joinedTS {
			t.joinedSeq++
		}
	}
	t.history = append(t.history, first)
	if len(t.history) > ownedHistory {
		t.history[0].disk.Forget()
		t.history[0] = nil
		t.history = t.history[1:]
		t.collectLocked()
	}
}

func (seg ownedSegment) bytes() ([]byte, error) {
	if seg.data != nil {
		return seg.data, nil
	}
	if seg.disk == nil {
		return nil, core.ErrNotFound
	}
	file, err := seg.disk.Open()
	if err != nil {
		return nil, core.ErrNotFound
	}
	defer file.Close()
	return io.ReadAll(file)
}

// rebaseLocked moves each clear fMP4 span by one offset, preserving the
// tracks' relative timing. Relays use the session clock. A passthrough
// keeps its opening clock. Anchor later spans to it, since individual
// cuts may start with audio earlier than the corresponding video.
func (t *ownedTimeline) rebaseLocked(seg *ownedSegment) {
	if seg.disc || len(t.window) == 0 && len(t.history) == 0 {
		t.spanShift, t.spanMeasured = nil, false
	}
	if seg.ext != "m4s" || seg.mapRes == "" || seg.key.method != "" {
		t.spanShift, t.spanMeasured, t.passOrigin = nil, true, nil
		return
	}
	if !t.spanMeasured {
		t.spanMeasured = true
		init, ok := t.resources[seg.mapRes]
		if !ok {
			t.passOrigin = nil
			return
		}
		scales := mp4Timescales(init.data)
		origin, ok := mp4SegmentStartSeconds(init.data, seg.data)
		if !ok || len(scales) == 0 {
			t.passOrigin = nil
			return
		}
		target := seg.start.Seconds()
		// A passthrough can hand off to a relay for overlong cuts.
		// That relay must follow the same origin as the opening media.
		if t.passOrigin != nil {
			target += *t.passOrigin
		} else if !t.rebaseMedia && !seg.rebase {
			offset := origin - target
			t.passOrigin = &offset
			return
		}
		shift := map[uint32]int64{}
		for id, scale := range scales {
			if d := int64(math.Round(origin*float64(scale))) - int64(math.Round(target*float64(scale))); d != 0 {
				shift[id] = d
			}
		}
		if len(shift) == 0 {
			return
		}
		t.spanShift = shift
		t.log.Info("owned live timeline aligned a media span", "seq", seg.seq, "media_start", time.Duration(origin*float64(time.Second)).Round(time.Millisecond), "target_start", time.Duration(target*float64(time.Second)), "origin", seg.origin)
	}
	if t.spanShift == nil {
		return
	}
	data, ok := rebaseFMP4(seg.data, t.spanShift)
	if !ok {
		t.log.Warn("owned live timeline could not move a segment's media onto the session clock", "seq", seg.seq, "origin", seg.origin)
		return
	}
	seg.data = data
}

// collectLocked drops init sections and keys no queued or listed segment
// references.
func (t *ownedTimeline) collectLocked() {
	live := map[string]bool{}
	liveSpans := map[int]bool{}
	for _, list := range [][]*ownedSegment{t.history, t.window, t.pending} {
		for _, s := range list {
			live[s.mapRes] = true
			live[s.key.res] = true
			if s.span > 0 {
				liveSpans[s.span] = true
			}
		}
	}
	for name := range t.resources {
		if !live[name] && !strings.HasPrefix(name, "slate-") {
			delete(t.resources, name)
		}
	}
	for id := range t.dashSpans {
		if !liveSpans[id] {
			delete(t.dashSpans, id)
		}
	}
}

// isFMP4 reports whether this timeline is publishing fMP4 segments with an init
// section that can be exposed directly as DASH without a second transcoder.
func (t *ownedTimeline) isFMP4() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := len(t.window) - 1; i >= 0; i-- {
		if t.window[i].ext == "m4s" && t.window[i].mapRes != "" {
			return true
		}
	}
	for i := len(t.pending) - 1; i >= 0; i-- {
		if t.pending[i].ext == "m4s" && t.pending[i].mapRes != "" {
			return true
		}
	}
	return false
}

// dashSnapshot returns an immutable availabilityStartTime and per-span DASH
// Periods for the current fMP4 window. Period start times and media-clock
// presentationTimeOffsets are anchored once per span so sliding old segments
// out of the window never shifts an active Period.
func (t *ownedTimeline) dashSnapshot(now time.Time) (origin time.Time, target time.Duration, periods []ownedDashPeriod, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.trimWindowLocked()
	var fmp4Segs []*ownedSegment
	for _, seg := range t.window {
		if seg.ext == "m4s" && seg.mapRes != "" {
			fmp4Segs = append(fmp4Segs, seg)
		}
	}
	if len(fmp4Segs) == 0 {
		return time.Time{}, 0, nil, false
	}
	if t.dashSpans == nil {
		t.dashSpans = map[int]*ownedDashSpan{}
	}
	for i := 0; i < len(fmp4Segs); {
		spanID := fmp4Segs[i].span
		if spanID <= 0 {
			spanID = 1
		}
		j := i + 1
		for j < len(fmp4Segs) {
			nextID := fmp4Segs[j].span
			if nextID <= 0 {
				nextID = 1
			}
			if nextID != spanID || fmp4Segs[j].mapRes != fmp4Segs[i].mapRes {
				break
			}
			j++
		}
		group := fmp4Segs[i:j]
		sp := t.dashSpanLocked(group[0])
		if sp == nil {
			i = j
			continue
		}
		segsCopy := make([]ownedSegment, len(group))
		for i, seg := range group {
			segsCopy[i] = *seg
		}
		periods = append(periods, ownedDashPeriod{
			id:        sp.id,
			start:     sp.start,
			mapRes:    sp.mapRes,
			tracks:    sp.tracks,
			originSec: sp.originSec,
			segs:      segsCopy,
		})
		i = j
	}
	if len(periods) == 0 {
		return time.Time{}, 0, nil, false
	}
	if t.dashOrigin.IsZero() {
		maxEnd := t.elapsed
		lastP := periods[len(periods)-1]
		lastSeg := lastP.segs[len(lastP.segs)-1]
		for _, tr := range lastP.tracks {
			if tr.Timescale == 0 {
				continue
			}
			if start, dur, ok := lastSeg.trackTime(tr); ok {
				endSec := float64(start+dur)/float64(tr.Timescale) - lastP.originSec
				if end := lastP.start + time.Duration(endSec*float64(time.Second)); end > maxEnd {
					maxEnd = end
				}
			}
		}
		// The first DASH request may deliberately follow publication by
		// one refresh. Dating the cut at request time would put its
		// successor in the future and consume that entire head start.
		if t.copyOutputDeadline && t.lastDur >= historyKeyframeGap && !t.lastAt.IsZero() && t.lastAt.Before(now) {
			now = t.lastAt
		}
		t.dashOrigin = now.Add(-maxEnd)
	}
	return t.dashOrigin, t.target, periods, true
}

func (t *ownedTimeline) dashSpanLocked(seg *ownedSegment) *ownedDashSpan {
	if seg.ext != "m4s" || seg.mapRes == "" {
		return nil
	}
	id := max(seg.span, 1)
	if sp := t.dashSpans[id]; sp != nil && sp.mapRes == seg.mapRes {
		return sp
	}
	init := t.resources[seg.mapRes]
	tracks, err := transcode.ParseDASHInit(init.data)
	if err != nil || seg.data == nil {
		return nil
	}
	var originSec float64
	haveOrigin := false
	for _, track := range tracks {
		if track.Timescale == 0 {
			continue
		}
		if start, _, ok := transcode.FMP4TrackSpan(seg.data, track.ID, track.DefaultDuration, track.EditShift); ok {
			seconds := float64(start) / float64(track.Timescale)
			if !haveOrigin || seconds < originSec {
				originSec, haveOrigin = seconds, true
			}
		}
	}
	if t.dashSpans == nil {
		t.dashSpans = map[int]*ownedDashSpan{}
	}
	sp := &ownedDashSpan{id: id, start: seg.start, mapRes: seg.mapRes, tracks: tracks, originSec: originSec}
	t.dashSpans[id] = sp
	return sp
}

func (t *ownedTimeline) dashInit(mapRes string) ([]byte, []transcode.DASHTrack, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if mapRes == "" {
		mapRes = t.mapRes
	}
	res, ok := t.resources[mapRes]
	if !ok || len(res.data) == 0 {
		return nil, nil, false
	}
	for _, sp := range t.dashSpans {
		if sp.mapRes == mapRes && len(sp.tracks) > 0 {
			return res.data, sp.tracks, true
		}
	}
	tracks, err := transcode.ParseDASHInit(res.data)
	if err != nil {
		return nil, nil, false
	}
	return res.data, tracks, true
}

func (t *ownedTimeline) dashSegment(seq int64) ([]byte, []transcode.DASHTrack, bool) {
	t.mu.Lock()
	t.trimWindowLocked()
	seg := t.segmentLocked(seq)
	if seg == nil || seg.ext != "m4s" || seg.mapRes == "" {
		t.mu.Unlock()
		return nil, nil, false
	}
	snapshot := *seg
	var tracks []transcode.DASHTrack
	if sp := t.dashSpans[max(seg.span, 1)]; sp != nil && sp.mapRes == seg.mapRes {
		tracks = sp.tracks
	}
	init := t.resources[seg.mapRes]
	t.mu.Unlock()
	if len(tracks) == 0 {
		var err error
		tracks, err = transcode.ParseDASHInit(init.data)
		if err != nil {
			return nil, nil, false
		}
	}
	data, err := snapshot.bytes()
	return data, tracks, err == nil
}

func (t *ownedTimeline) slateProfileLocked() slateProfile {
	p := t.hint
	if t.format.video == "hevc" || t.format.video == "h264" {
		p.video = t.format.video
	}
	if t.format.width > 0 {
		p.width, p.height = t.format.width, t.format.height
	}
	if len(t.format.audio) > 0 {
		a := t.format.audio[0]
		switch a.codec {
		case "aac", "ac3", "eac3":
			p.audio = a.codec
		}
		if p.audio == a.codec && a.rate > 0 {
			p.sampleRate = a.rate
		}
		if p.audio == a.codec && a.channels > 0 {
			p.channels = a.channels
		}
	}
	if t.mapRes != "" && !strings.HasPrefix(t.mapRes, "slate-") {
		p.container = "fmp4"
		// The opening probe can belong to an earlier producer. Use the
		// decoder configuration the viewer actually received.
		tracks, _ := transcode.ParseDASHInit(t.resources[t.mapRes].data)
		for _, tr := range tracks {
			codec, _, _ := strings.Cut(tr.Codec, ".")
			switch codec {
			case "hvc1", "hev1", "dvh1", "dvhe":
				p.video, p.width, p.height = "hevc", tr.Width, tr.Height
			case "avc1", "avc3":
				p.video, p.width, p.height = "h264", tr.Width, tr.Height
			case "mp4a", "ac-3", "ec-3":
				p.audio = map[string]string{"mp4a": "aac", "ac-3": "ac3", "ec-3": "eac3"}[codec]
				p.sampleRate, p.channels = tr.SampleRate, tr.Channels
				if a, ok := transcode.HoldAudio(t.resources[t.mapRes].data); ok {
					p.sampleRate, p.channels = a.SampleRate, a.Channels
				}
			}
		}
	} else if p.container == "" {
		p.container = "ts"
	}
	if t.target > 0 {
		p.segment = min(2*time.Second, t.target)
	}
	return p.normalized()
}

// warmSlate asks for the slate of the current profile so it is encoded
// before it is needed.
func (t *ownedTimeline) warmSlate() {
	if t.slates == nil {
		return
	}
	t.mu.Lock()
	p := t.slateProfileLocked()
	skip := t.copyOutputDeadline && !t.leavesStill.Load() && (t.listsHEVCLocked() || t.format.video == "" && t.mapRes == "" && p.video == "hevc")
	t.mu.Unlock()
	if !skip {
		t.slates(p)
	}
}

func (t *ownedTimeline) publishSlateLocked() bool {
	clip := t.heldPicture
	if clip == nil {
		clip = t.slates(t.slateProfileLocked())
	}
	if clip == nil || clip.dur <= 0 || segmentHLSTarget(clip.dur) > t.target {
		return false
	}
	seg := &ownedSegment{dur: clip.dur, ext: clip.ext, slate: true, origin: "slate"}
	k := t.slating
	data := clip.data
	if clip.repeat != nil {
		data = clip.repeat(int(k) + 1)
	}
	if clip.ext == "m4s" {
		if t.heldPicture == nil {
			t.resources[clip.initRes] = ownedResource{data: clip.init, ctype: "video/mp4"}
		}
		seg.mapRes = clip.initRes
		seg.data = shiftFMP4(data, clip.scales, float64(k)*clip.dur.Seconds(), uint32(k+1))
	} else {
		if k == 0 {
			t.tsTicks, t.tsCC = 0, nil
			if t.heldPicture == nil {
				seg.data = data
				t.tsTicks, t.tsCC = t.tsJoinLocked(seg)
				seg.joinedTS = t.tsCC != nil && t.mapRes == ""
			}
			if t.tsCC == nil {
				t.tsCC = map[uint16]byte{}
			}
		}
		seg.data = shiftTS(data, t.tsTicks+int64(k)*int64(clip.dur.Seconds()*90000+0.5), t.tsCC)
	}
	if k == 0 {
		if t.heldPicture == nil {
			seg.disc = true
			t.spans++
		}
		t.slateRuns++
		t.needDisc = true
		t.log.Warn("owned live timeline publishing slate", "since_last_segment", t.now().Sub(t.lastAt), "target", t.target, "reserve_depth", t.depthLocked(),
			"producing", t.producing != nil && t.producing(), "input_failed", t.inputFailed, "fetch_in_flight", t.inflight)
	}
	if t.heldPicture != nil {
		seg.span = t.spans
	}
	t.slating++
	t.slateSegments++
	t.slateTime += clip.dur
	at := t.lastAt.Add(t.nextDueLocked())
	if now := t.now(); at.After(now) || now.Sub(at) > time.Second {
		at = now
	}
	t.appendLocked(seg, at)
	return true
}

// requestOpeningWindow lets a cold browser tune consume cuts already available
// without waiting for their normal publication cadence. Later media stays paced.
func (t *ownedTimeline) requestOpeningWindow(count int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.nextSeq < int64(count) {
		t.openingDemand = max(t.openingDemand, int64(count))
		t.tickLocked(t.now())
	}
}

// waitStarted blocks until the first playlist exists.
func (t *ownedTimeline) waitStarted(ctx context.Context) error {
	return t.waitStartedSegments(ctx, 1)
}

func (t *ownedTimeline) waitStartedSegments(ctx context.Context, count int) error {
	for {
		t.mu.Lock()
		if len(t.window) >= count {
			t.mu.Unlock()
			return nil
		}
		if t.err != nil {
			err := t.err
			t.mu.Unlock()
			return err
		}
		ch := t.notify
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// segment returns segment seq, waiting briefly when the client asks for the
// one about to be published.
func (t *ownedTimeline) segment(ctx context.Context, seq int64) (*ownedSegment, bool, error) {
	deadline := time.NewTimer(2 * max(t.targetDuration(), 2*time.Second))
	defer deadline.Stop()
	paced := false
	for {
		t.mu.Lock()
		t.trimWindowLocked()
		if seg := t.segmentLocked(seq); seg != nil {
			if end := seg.start + seg.dur; t.copyOutputDeadline && end > t.fetchedUntil {
				now := t.now()
				remaining := max(0, t.fetchedDur-now.Sub(t.fetchedAt))
				if seg.start != t.fetchedUntil {
					remaining = 0
				}
				t.fetchedUntil, t.fetchedAt, t.fetchedDur = end, now, remaining+seg.dur
			}
			snapshot := *seg
			t.mu.Unlock()
			data, err := snapshot.bytes()
			if err != nil {
				return nil, paced, err
			}
			snapshot.data = data
			return &snapshot, paced, nil
		}
		if t.closed || seq < t.nextSeq || seq > t.nextSeq+2 {
			t.mu.Unlock()
			return nil, paced, core.ErrNotFound
		}
		paced = true
		ch := t.notify
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, paced, ctx.Err()
		case <-deadline.C:
			return nil, paced, core.ErrNotFound
		case <-ch:
		}
	}
}

func (t *ownedTimeline) segmentLocked(seq int64) *ownedSegment {
	if len(t.window) > 0 {
		if i := seq - t.window[0].seq; i >= 0 && i < int64(len(t.window)) {
			return t.window[i]
		}
	}
	for _, seg := range t.history {
		if seg.seq == seq {
			return seg
		}
	}
	return nil
}

func (t *ownedTimeline) resource(name string) (ownedResource, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.resources[name]
	return r, ok
}

// render writes the media playlist. seg and res build session-scoped URIs.
func (t *ownedTimeline) render(seg func(seq int64, ext string) string, res func(name string) string) []byte {
	body, _ := t.renderSnapshot(seg, res, core.ClientCaps{}, 0)
	return body
}

// Plex on tvOS stops fetching media at a discontinuity even when the
// programme picture and sound configuration have not changed. Only omit
// the marker for that viewer when the transport clock continued. The
// splice still belongs to the shared timeline, including recordings.
func (s *ownedSegment) markDiscontinuity(continuousTS bool) bool {
	return s.disc && !(continuousTS && s.joinedTS)
}

func (t *ownedTimeline) discSequenceLocked(continuousTS bool) int64 {
	if continuousTS {
		return t.discSeq - t.joinedSeq
	}
	return t.discSeq
}

// joinFrom is the piece the list of a viewer who comes now begins with, so that it holds
// what a channel tuned afresh holds: hold, or everything while there is less. -1 while
// nothing is listed.
func (t *ownedTimeline) joinFrom(hold time.Duration) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	hold = max(hold, t.handOver)
	var held time.Duration
	for i := len(t.window) - 1; i >= 0; i-- {
		if held += t.window[i].dur; held >= hold || i == 0 {
			return t.window[i].seq
		}
	}
	return -1
}

// renderSnapshot binds the anchor and body under the same publication lock. The list
// begins with the piece from, or with the oldest where that has gone.
func (t *ownedTimeline) renderSnapshot(seg func(int64, string) string, res func(string) string, caps core.ClientCaps, from int64) ([]byte, frontend.LiveWindow) {
	continuousTS := plexOnAppleTV(caps)
	exact := caps.Protocol == "vela"
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.leavesStill.Load() && t.copyOutputDeadline && len(t.window) > 0 && t.listsHEVCLocked() {
		now := t.now()
		t.holdAtLookLocked(now)
		t.looked = now
	}
	if t.leavesStill.Load() && len(t.window) > 0 {
		now := t.now()
		if !t.looked.IsZero() && now.Sub(t.looked) < max(t.look, t.target)/2 {
			t.crowded = now
		}
		t.foundNew = t.looked.IsZero() || t.lastAt.After(t.looked)
		t.looked = now
	}
	window, _ := t.liveWindowLocked()
	listed, discSeq := t.window, t.discSequenceLocked(continuousTS)
	for len(listed) > 0 && listed[0].seq < from {
		if listed[0].markDiscontinuity(continuousTS) {
			discSeq++
		}
		listed = listed[1:]
	}
	var b bytes.Buffer
	version := 3
	for _, s := range listed {
		if s.mapRes != "" {
			version = max(version, 7)
		}
		if s.key.format != "" {
			version = max(version, 5)
		}
	}
	b.WriteString("#EXTM3U\n")
	fmt.Fprintf(&b, "#EXT-X-VERSION:%d\n", version)
	target := t.target
	if target == 0 {
		target = t.projectedTargetLocked()
	}
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", int(target/time.Second))
	if t.startBehind > 0 {
		// RFC 8216: a negative TIME-OFFSET must not exceed the playlist's
		// duration. A fresh window holds less than the desired start depth
		// (one 1.6 s segment against a 12 s offset), and Safari/AVPlayer
		// reject such a playlist, so clamp it to what the window holds.
		var held time.Duration
		for _, s := range listed {
			held += s.dur
		}
		if offset := min(max(t.startBehind, 3*t.target), held); offset > 0 {
			fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.3f,PRECISE=NO\n", offset.Seconds())
		}
	}
	first := t.nextSeq
	if len(listed) > 0 {
		first = listed[0].seq
	}
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discSeq)
	var key ownedKey
	mapRes := ""
	for i, s := range listed {
		if s.markDiscontinuity(continuousTS) {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if i == 0 && s.key.method != "" || i > 0 && s.key != key {
			if s.key.method == "" {
				b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
			} else {
				fmt.Fprintf(&b, "#EXT-X-KEY:METHOD=%s,URI=%q", s.key.method, res(s.key.res))
				if s.key.iv != "" {
					fmt.Fprintf(&b, ",IV=%s", s.key.iv)
				}
				if s.key.format != "" {
					fmt.Fprintf(&b, ",KEYFORMAT=%q", s.key.format)
				}
				if s.key.versions != "" {
					fmt.Fprintf(&b, ",KEYFORMATVERSIONS=%q", s.key.versions)
				}
				b.WriteByte('\n')
			}
		}
		key = s.key
		if s.mapRes != "" && (i == 0 || s.disc || s.mapRes != mapRes) {
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", res(s.mapRes))
		}
		mapRes = s.mapRes
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", s.pdt.UTC().Format("2006-01-02T15:04:05.000Z"))
		precision := 3
		if exact {
			precision = 9
		}
		fmt.Fprintf(&b, "#EXTINF:%.*f,\n%s\n", precision, s.dur.Seconds(), seg(s.seq, s.ext))
	}
	return b.Bytes(), window
}

func (t *ownedTimeline) playlistWindow() time.Duration {
	if t.windowSpan > 0 {
		return t.windowSpan
	}
	return ownedWindowSpan
}

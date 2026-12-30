package livetv

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// slateTS is one TS packet carrying a PES with a PTS, enough for shiftTS.
func slateTS(pts uint64) []byte {
	p := make([]byte, tsPacket)
	p[0], p[1], p[2], p[3] = 0x47, 0x41, 0x00, 0x10 // PUSI, PID 0x100, payload only
	pes := []byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}
	shiftPESTime(pes[9:14], int64(pts)-1)
	copy(p[4:], pes)
	for i := 4 + len(pes); i < tsPacket; i++ {
		p[i] = 0xff
	}
	return p
}

func ptsOf(p []byte) uint64 {
	t := p[4+9:]
	return uint64(t[0]>>1&7)<<30 | uint64(t[1])<<22 | uint64(t[2]>>1)<<15 | uint64(t[3])<<7 | uint64(t[4]>>1)
}

type renderedSeg struct {
	seq     int64
	discSeq int64 // discontinuity sequence number the segment belongs to
	dur     float64
	uri     string
}

// parseOwned reads what a client derives from one playlist: each segment's
// media sequence number and discontinuity sequence number.
func parseOwned(t *testing.T, body []byte) (target int, segs []renderedSeg) {
	t.Helper()
	var seq, disc int64
	var dur float64
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			target, _ = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			seq, _ = strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64)
		case strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			disc, _ = strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"), 10, 64)
		case line == "#EXT-X-DISCONTINUITY":
			disc++
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			dur, _ = strconv.ParseFloat(v, 64)
		case line != "" && !strings.HasPrefix(line, "#"):
			segs = append(segs, renderedSeg{seq: seq, discSeq: disc, dur: dur, uri: line})
			seq++
		}
	}
	return target, segs
}

func TestOwnedTimelineKeepsPublishingWhileReplacementWarms(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	tl := newOwnedTimeline("handoff", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
		func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
	tl.inputHealth = func() (UpstreamHealth, bool) { return UpstreamHealth{Connected: true, Kind: "hls"}, true }
	tl.expectStart(1, 4*time.Second)
	tl.ingest(&ownedSegment{ext: "ts", dur: 4 * time.Second})
	tl.producerChanging()
	clock = clock.Add(lateSegmentTargets * 4 * time.Second)
	tl.tickLocked(clock)
	tl.ingest(&ownedSegment{ext: "ts", dur: 4 * time.Second, disc: true})

	target, segments := parseOwned(t, tl.render(func(seq int64, _ string) string { return strconv.FormatInt(seq, 10) },
		func(name string) string { return name }))
	if target != 4 || len(segments) != 3 || tl.slateSegments != 1 {
		t.Fatalf("handoff playlist target = %d, segments = %+v, slate segments = %d", target, segments, tl.slateSegments)
	}
	for i, seg := range segments {
		if seg.seq != int64(i) || seg.discSeq != int64(i) {
			t.Fatalf("segment = %+v, want media and discontinuity sequence %d", seg, i)
		}
	}
	for range 24 {
		tl.ingest(&ownedSegment{ext: "ts", dur: time.Second})
	}
	target, segments = parseOwned(t, tl.render(func(seq int64, _ string) string { return strconv.FormatInt(seq, 10) },
		func(name string) string { return name }))
	var duration float64
	for _, seg := range segments {
		duration += seg.dur
		if seg.discSeq != 2 {
			t.Fatalf("aged playlist lost discontinuity sequence for segment %+v", seg)
		}
	}
	if duration < 3*float64(target) {
		t.Fatalf("aged playlist holds %vs with a target of %ds", duration, target)
	}
}

// The owned timeline's numbering is what lets Ether splice recoveries into
// one stream. Across a long session with slate runs, codec splices and a
// sliding window: media sequence numbers only grow, every segment keeps its
// discontinuity sequence number in every later playlist (RFC 8216 4.3.3.3),
// the target never changes, slate fills every deadline breach, and
// consecutive slate segments play as one clip (continuous timestamps).
func TestOwnedTimelineSplicesKeepNumberingConsistent(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	slate := &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(900000)}
	tl := newOwnedTimeline("t", slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time { return clock }, 0,
		func(slateProfile) *slateClip { return slate })
	tl.expectStart(3, 4*time.Second)
	aac := mediaFormat{known: true, video: "h264", audio: []audioFormat{{pid: 257, codec: "aac", rate: 48000, channels: 2}}}
	ac3 := mediaFormat{known: true, video: "h264", audio: []audioFormat{{pid: 257, codec: "ac3", rate: 48000, channels: 6}}}
	n := 0
	media := func(f mediaFormat) {
		n++
		tl.ingest(&ownedSegment{dur: 4 * time.Second, ext: "ts", data: []byte{byte(n)}, format: f})
	}
	advance := func(d time.Duration) {
		for end := clock.Add(d); clock.Before(end); {
			clock = clock.Add(100 * time.Millisecond)
			tl.mu.Lock()
			tl.tickLocked(clock)
			tl.mu.Unlock()
		}
	}
	seen := map[int64]renderedSeg{}
	var lastFirst int64 = -1
	check := func() []renderedSeg {
		t.Helper()
		target, segs := parseOwned(t, tl.render(func(seq int64, ext string) string { return strconv.FormatInt(seq, 10) + "." + ext }, func(n string) string { return n }))
		if target != 4 {
			t.Fatalf("target duration changed to %d", target)
		}
		if len(segs) == 0 || segs[0].seq < lastFirst {
			t.Fatalf("media sequence went backwards: %+v", segs)
		}
		lastFirst = segs[0].seq
		for _, s := range segs {
			if prev, ok := seen[s.seq]; ok && prev.discSeq != s.discSeq {
				t.Fatalf("segment %d moved from discontinuity %d to %d", s.seq, prev.discSeq, s.discSeq)
			}
			seen[s.seq] = s
		}
		return segs
	}

	for i := 0; i < 3; i++ {
		media(aac)
	}
	if segs := check(); len(segs) != 3 {
		t.Fatalf("first playlist has %d segments", len(segs))
	}
	// The source stalls: wait for two target durations without new media.
	advance(8*time.Second - 100*time.Millisecond)
	if tl.slateSegments != 0 {
		t.Fatal("slate before the deadline")
	}
	advance(200 * time.Millisecond)
	if tl.slateSegments != 1 {
		t.Fatalf("no slate at the deadline: %d", tl.slateSegments)
	}
	advance(6 * time.Second)
	check()
	var slates []*ownedSegment
	for _, s := range tl.window {
		if s.slate {
			slates = append(slates, s)
		}
	}
	if len(slates) < 3 || !slates[0].disc || slates[1].disc {
		t.Fatalf("slate run not spliced as one clip: %d slates", len(slates))
	}
	if d := ptsOf(slates[1].data) - ptsOf(slates[0].data); d != 180000 {
		t.Fatalf("consecutive slate timestamps differ by %d, want 2s", d)
	}
	// The source returns with an unannounced AAC -> AC3 change: both the
	// rejoin and the codec change are marked.
	media(aac)
	advance(4 * time.Second)
	media(ac3)
	advance(100 * time.Millisecond)
	if tl.codecSplices != 1 {
		t.Fatalf("codec change not marked: %d", tl.codecSplices)
	}
	segs := check()
	last := segs[len(segs)-1]
	if prev := segs[len(segs)-2]; last.discSeq != prev.discSeq+1 {
		t.Fatalf("codec change shares a discontinuity span: %+v %+v", prev, last)
	}
	// A long session slides the window; numbering stays consistent.
	for i := 0; i < 40; i++ {
		media(ac3)
		advance(4 * time.Second)
		check()
	}
	segs = check()
	if len(segs) > 8 || len(segs) < ownedMinWindow {
		t.Fatalf("window holds %d segments", len(segs))
	}
	if segs[0].discSeq != tl.discSeq || tl.discSeq < 3 {
		t.Fatalf("discontinuity sequence %d does not count what slid out", tl.discSeq)
	}
}

// With a reserve, the backlog primes the timeline and publication paces at
// real time: a provider stall shorter than the reserve never reaches slate.
func TestOwnedTimelineReserveAbsorbsAStall(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	slate := &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)}
	tl := newOwnedTimeline("t", slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time { return clock }, 12*time.Second,
		func(slateProfile) *slateClip { return slate })
	tl.expectStart(3, 4*time.Second)
	for i := 0; i < 6; i++ { // three to start, twelve seconds of reserve
		tl.ingest(&ownedSegment{dur: 4 * time.Second, ext: "ts"})
	}
	if len(tl.window) != 3 || tl.depth() != 12*time.Second {
		t.Fatalf("start: window %d, reserve %v", len(tl.window), tl.depth())
	}
	for i := 0; i < 110; i++ { // eleven seconds without the provider
		clock = clock.Add(100 * time.Millisecond)
		tl.mu.Lock()
		tl.tickLocked(clock)
		tl.mu.Unlock()
	}
	if tl.slateSegments != 0 || len(tl.window) != 5 || tl.depth() != 4*time.Second {
		t.Fatalf("reserve did not pace the stall: slate %d window %d depth %v", tl.slateSegments, len(tl.window), tl.depth())
	}
}

// A long segment (a copy cut late across a timestamp jump) must not hold
// the playlist still for its whole length when the next cut is ready. A
// missing cut only becomes slate after two target durations without media.
func TestOwnedTimelineAdvancesWithinTargetAfterLongSegment(t *testing.T) {
	for _, next := range []bool{true, false} {
		clock := time.Unix(1_000_000, 0)
		tl := newOwnedTimeline("t", slog.New(slog.NewTextHandler(io.Discard, nil)), func() time.Time { return clock }, 12*time.Second,
			func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
		tl.expectStart(2, 2*time.Second)
		tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts"})
		tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts"})
		clock = clock.Add(2 * time.Second)
		tl.ingest(&ownedSegment{dur: 4100 * time.Millisecond, ext: "ts"})
		if next {
			tl.ingest(&ownedSegment{dur: 2 * time.Second, ext: "ts"})
		}
		published := tl.nextSeq
		start := clock
		for clock.Sub(start) < 4*time.Second && tl.nextSeq == published {
			clock = clock.Add(100 * time.Millisecond)
			tl.mu.Lock()
			tl.tickLocked(clock)
			tl.mu.Unlock()
		}
		deadline := 4 * time.Second
		if next {
			deadline = 2 * time.Second
		}
		if gap := clock.Sub(start); tl.nextSeq == published || gap > deadline {
			t.Fatalf("next segment waiting=%v: playlist unchanged for %v after a 4.1 s segment", next, gap)
		}
	}
}

func TestOwnedCopyOutputDeadlineWithHealthyInput(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	tl := newOwnedTimeline("copy-deadline", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
		func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
	tl.inputHealth = func() (UpstreamHealth, bool) { return UpstreamHealth{Connected: true, Kind: "hls"}, true }
	tl.setRelayOutputDeadline(false, true, false)
	tl.expectStart(1, 6*time.Second)
	tl.ingest(&ownedSegment{ext: "ts", dur: 5 * time.Second})
	clock = clock.Add(lateSegmentTargets*6*time.Second - time.Millisecond)
	tl.tickLocked(clock)
	if len(tl.window) != 1 {
		t.Fatal("replaced the source before the deadline")
	}
	clock = clock.Add(time.Millisecond)
	tl.tickLocked(clock)
	if len(tl.window) != 2 || !tl.window[1].slate || tl.window[1].seq != 1 || !tl.window[1].disc {
		t.Fatal("healthy transport kept the copy output deadline from publishing slate")
	}
}

// A late segment is not an outage. One piece of slate instead of a segment
// that came 0.3 s late stopped the picture of an Android TV box for good.
func TestALateSegmentIsAwaitedWhileTheProviderSends(t *testing.T) {
	sending := UpstreamHealth{Kind: "ts", Connected: true, LiveSocket: true, StallAfter: tapStallAfter, DataAge: 50 * time.Millisecond}
	silent := sending
	silent.Connected, silent.Stalled, silent.DataAge = false, true, tapStallAfter
	failed := silent
	failed.Failed = true
	copied := func(tl *ownedTimeline) { tl.setRelayOutputDeadline(false, true, false) }
	heldCut := func(tl *ownedTimeline) { tl.setRelayOutputDeadline(false, true, true) }
	encoded := func(tl *ownedTimeline) { tl.setRelayOutputDeadline(true, false, false) }
	replaced := func(tl *ownedTimeline) { tl.producerChanging() }
	passthrough := func(tl *ownedTimeline) { tl.passthroughOutputDeadline = true }
	ended := func(tl *ownedTimeline) { tl.noteInputFailure() }
	copiedFor := func(caps core.ClientCaps) func(*ownedTimeline) {
		return func(tl *ownedTimeline) { copied(tl); tl.leavesStill.Store(leavesStillPlaylist(caps)) }
	}
	for _, tc := range []struct {
		name   string
		mode   func(*ownedTimeline)
		health *UpstreamHealth
		slate  time.Duration // after the newest segment
	}{
		{"copied for Apple, the provider sends", func(tl *ownedTimeline) { copied(tl); tl.leavesStill.Store(true) }, &sending, 2500 * time.Millisecond},
		{"copied for Vela in Safari, the provider sends", copiedFor(core.ClientCaps{Product: "Vela", Platform: "web", AppleBrowserHLS: true}), &sending, 2500 * time.Millisecond},
		{"copied for Vela in Chrome, the provider sends", copiedFor(core.ClientCaps{Product: "Vela", Platform: "web"}), &sending, 6 * time.Second},
		{"Ether's encoder ended for Apple, the provider sends", func(tl *ownedTimeline) { ended(tl); tl.leavesStill.Store(true) }, &sending, 2500 * time.Millisecond},
		{"copied, the provider sends", copied, &sending, 6 * time.Second},
		{"copied, the provider is silent", copied, &silent, 2250 * time.Millisecond},
		{"copied, the input is gone", copied, &failed, 2 * time.Second},
		{"copied cut held for the encoder, the provider sends", heldCut, &sending, 6 * time.Second},
		{"copied cut held for the encoder, the provider is silent", heldCut, &silent, 2250 * time.Millisecond},
		{"encoded, the provider sends", encoded, &sending, 6 * time.Second},
		{"encoded, the provider is silent", encoded, &silent, 2500 * time.Millisecond},
		{"another producer starts, the provider sends", replaced, &sending, 6 * time.Second},
		{"Ether's encoder ended, the provider sends", ended, &sending, 6 * time.Second},
		{"Ether's encoder ended, the provider is silent", ended, &silent, 2 * time.Second},
		{"passed on, the provider refuses", ended, nil, 2 * time.Second},
		{"passed on, no new segment listed", passthrough, nil, 4 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := time.Unix(1_000_000, 0)
			tl := newOwnedTimeline("late", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
				func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
			if tc.health != nil {
				tl.inputHealth = func() (UpstreamHealth, bool) { return *tc.health, true }
			}
			tc.mode(tl)
			tl.expectStart(1, 2*time.Second)
			tl.ingest(&ownedSegment{ext: "ts", dur: 2 * time.Second})
			tc.mode(tl)
			clock = clock.Add(tc.slate - time.Millisecond)
			tl.tickLocked(clock)
			if tl.slateSegments != 0 {
				t.Fatalf("slate before %s", tc.slate)
			}
			clock = clock.Add(time.Millisecond)
			tl.tickLocked(clock)
			if tl.slateSegments != 1 {
				t.Fatalf("slate segments after %s = %d, want 1", tc.slate, tl.slateSegments)
			}
		})
	}
}

func TestOwnedCopyHandoffPacesHolds(t *testing.T) {
	clock := time.Unix(1_000_000, 0)
	tl := newOwnedTimeline("copy-handoff", slog.New(slog.DiscardHandler), func() time.Time { return clock }, 0,
		func(slateProfile) *slateClip { return &slateClip{ext: "ts", dur: 2 * time.Second, data: slateTS(0)} })
	tl.inputHealth = func() (UpstreamHealth, bool) { return UpstreamHealth{Connected: true, Kind: "hls"}, true }
	tl.setRelayOutputDeadline(false, true, true)
	tl.expectStart(1, 6*time.Second)
	tl.ingest(&ownedSegment{ext: "ts", dur: 5 * time.Second})

	clock = clock.Add(lateSegmentTargets * 6 * time.Second)
	tl.tickLocked(clock)
	if len(tl.window) != 2 || !tl.window[1].slate {
		t.Fatal("copy did not publish a hold at the deadline")
	}
	tl.setRelayOutputDeadline(false, false, true)
	tl.producerChanging()
	clock = clock.Add(4 * time.Second)
	tl.tickLocked(clock)
	if len(tl.window) != 2 {
		t.Fatal("handoff published another hold before the playlist deadline")
	}
	tl.ingest(&ownedSegment{ext: "ts", dur: 2 * time.Second})
	if len(tl.window) != 3 || tl.window[2].slate || !tl.window[2].disc {
		t.Fatal("handoff did not publish the replacement's first media after the hold")
	}
}

func TestRadioFormatChangesStayOnPassthrough(t *testing.T) {
	for _, typ := range []byte{0, 0xea, 0x42, 0xd1, 0x1b} {
		t.Run(strconv.FormatUint(uint64(typ), 16), func(t *testing.T) {
			checkPassthroughFormatChanges(t, typ)
		})
	}
}

func checkPassthroughFormatChanges(t *testing.T, videoType byte) {
	t.Helper()
	now := time.Unix(1000, 0)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tl := newOwnedTimeline("radio", log, func() time.Time { return now }, 0, nil)
	if tl.audioOnly() {
		t.Fatal("unknown format treated as radio")
	}
	tl.expectStart(1, 2*time.Second)
	requested := false
	p := &passthroughProducer{tl: tl, log: log, viewer: func() *session {
		requested = true
		return nil
	}}
	in := newHLSIngest(tl, &steadyOrigin{}, log, 0, 2)
	for i, channels := range []byte{2, 1, 2} {
		// AAC changes layout on two cuts without discontinuity tags.
		pmt := makeSyntheticPMT(100, 0, 257)
		if videoType != 0 {
			pmt = makeSyntheticPMT(100, 256, 257)
			ownedPSISection(tsPayload(pmt), 2)[12] = videoType
		}
		data := append(makeSyntheticPAT(100), pmt...)
		pts := int64(i) * 180000
		pes := append(pesHeader(0xc0, pts, pts), 0xff, 0xf1, 0x4c, channels<<6, 1, 0x1f, 0xfc, 0)
		data = append(data, makeSyntheticTSPacket(257, true, false, pes)...)
		cut := playlistSegment{uri: strconv.Itoa(i) + ".ts", dur: 2 * time.Second}
		in.prefetched = map[string][]byte{segmentKey(cut): data}
		seg, err := in.fetch(t.Context(), cut, cut.dur)
		if err != nil {
			t.Fatal(err)
		}
		tl.ingest(seg)
		p.watchChurn(t.Context())
		now = now.Add(cut.dur)
	}
	if p.seenSplices != 2 {
		t.Fatalf("observed %d format changes, want two", p.seenSplices)
	}
	if requested != (videoType != 0) {
		t.Fatalf("video type %#x, requested hand-off = %v", videoType, requested)
	}
}

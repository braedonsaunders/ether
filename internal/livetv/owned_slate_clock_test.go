package livetv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

func clockTestPiece(start, lead int64, frames int) []byte {
	const frame = 1800 // 50 fps
	g := tsGen{cc: map[int]byte{}, ac3: true}
	b := g.psi()
	for i := range frames {
		pts := start + int64(i)*frame
		dts := pts - lead
		b = append(b, g.pkt(0x100, true, pcrField(dts-63000), pesHeader(0xe0, pts, dts))...)
		b = append(b, g.pkt(0x101, true, nil, pesHeader(0xbd, pts, pts))...)
	}
	// pesHeader leaves the low marker bits unset. Emit valid PES fields
	// so byte comparisons also work on the unshifted cuts.
	shiftTSPackets(b, 0, nil)
	return b
}

// The copied channel has two frames of decode lead. The independently
// encoded reconnect screen starts at 1.4 s with no reordered frames.
// A demuxer reading the TS across the two HLS discontinuities must not
// see a clock reset (or mistake it for a 33-bit wrap).
func TestRelaySlateKeepsTransportClock(t *testing.T) {
	const frame = 1800
	const cut = 1500 * time.Millisecond
	for _, start := range []int64{208 * 90000, tsClockWrap - 2*90000} {
		now := time.Unix(1000000, 0)
		slate := &slateClip{data: clockTestPiece(126000, 0, 100), ext: "ts", dur: 2 * time.Second}
		original := bytes.Clone(slate.data)
		tl := newOwnedTimeline("test", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, func(slateProfile) *slateClip { return slate })
		tl.rebaseMedia = true
		tl.expectStart(1, 2*time.Second)
		media := func(i int64) *ownedSegment {
			return &ownedSegment{data: clockTestPiece(start+i*75*frame, 2*frame, 75), ext: "ts", dur: cut}
		}
		tl.ingest(media(0))
		for range 2 {
			now = now.Add(2 * time.Second)
			if !tl.publishSlateLocked() {
				t.Fatal("missing slate")
			}
		}
		tl.ingest(media(1))
		tl.ingest(media(2))
		if !bytes.Equal(original, slate.data) {
			t.Fatal("rewrote shared slate")
		}
		now = now.Add(2 * time.Second)
		if !tl.publishSlateLocked() {
			t.Fatal("missing second reconnect")
		}
		tl.ingest(media(3))
		// A plain discontinuity after the slate must retain the elapsed
		// slate time. A replacement producer then brings a fresh clock.
		next := media(4)
		next.disc = true
		tl.ingest(next)
		tl.splice(true)
		tl.ingest(&ownedSegment{data: clockTestPiece(126000, 0, 75), ext: "ts", dur: cut})
		tl.ingest(&ownedSegment{data: clockTestPiece(126000+75*frame, 0, 75), ext: "ts", dur: cut})
		target, segs := parseOwned(t, []byte(renderOwnedPlaylist(tl)))
		if target != 2 || len(segs) != 10 {
			t.Fatalf("unexpected list %d %+v", target, segs)
		}
		cc := map[int]byte{}
		var prev dvrTSClockRange
		var recorded *dvr.CaptureTSClock
		for i, s := range tl.window {
			if segs[i].seq != int64(i) || segs[i].discSeq != []int64{0, 1, 1, 2, 2, 3, 4, 5, 6, 6}[i] {
				t.Fatal(segs)
			}
			clock, ok := dvrTSTiming(s.data, s.dur)
			audio, sound := dvrPESTiming(s.data, "audio", s.dur)
			if !ok || !sound || !clock.hasPCR || clock.firstPTS != audio.firstPTS {
				t.Fatalf("segment %d: %+v %+v", i, clock, audio)
			}
			if i > 0 {
				if gap := tsClockDistance(clock.firstPTS, prev.endPTS); gap < 0 || gap > 2*frame || tsClockDistance(clock.firstDTS, prev.lastDTS) <= 0 || tsClockDistance(clock.firstPCR, prev.lastPCR) <= 0 {
					t.Fatalf("segment %d: clock jumped %d ticks: %+v -> %+v", i, gap, prev, clock)
				}
			}
			recording, nextClock := dvrTransportPiece(s.data, s.dur, recorded, s.disc)
			if !bytes.Equal(s.data, recording) {
				t.Fatalf("DVR moved segment %d a second time", i)
			}
			recorded = nextClock
			prev = clock
			for b := s.data; len(b) >= tsPacket; b = b[tsPacket:] {
				id := pid(b)
				if last, ok := cc[id]; ok && b[3]&15 != (last+1)&15 {
					t.Fatalf("segment %d PID %d: continuity %d -> %d", i, id, last, b[3]&15)
				}
				cc[id] = b[3] & 15
			}
		}
	}
}

type clockTestOrigin struct {
	renewalTestOrigin
	a, b []byte
}

func (o clockTestOrigin) get(_ context.Context, name string, _, _ int64) ([]byte, error) {
	if name == "a.ts" {
		return o.a, nil
	}
	return o.b, nil
}

func TestPassthroughJoinsKeepSourceIdentity(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.5,\na.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:1.5,\nb.ts\n"
	origin := clockTestOrigin{playlist, clockTestPiece(208*90000, 0, 75), clockTestPiece(126000, 0, 75)}
	original := bytes.Clone(origin.b)
	log := slog.New(slog.DiscardHandler)
	now := time.Unix(1000000, 0)
	clip := &slateClip{data: clockTestPiece(126000, 0, 100), ext: "ts", dur: 2 * time.Second}
	tl := newOwnedTimeline("source", log, func() time.Time { return now }, 0, func(slateProfile) *slateClip { return clip })
	in := newHLSIngest(tl, origin, log, 0, 2)
	in.passthrough = true
	if ok, err := in.step(t.Context()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if len(tl.window) != 2 || !bytes.Equal(tl.window[0].data, origin.a) || !tl.window[1].disc {
		t.Fatal("unexpected source window")
	}
	if !bytes.Equal(origin.b, original) || in.position.digest != sha256.Sum256(original) {
		t.Fatal("renewal lost the source bytes")
	}
	published := tl.window[1].data
	clock, ok := dvrTSTiming(published, 1500*time.Millisecond)
	if !ok || clock.firstPTS != 208*90000+135000 || len(published) != len(original) {
		t.Fatal("did not join the second source", clock)
	}
	if !tl.publishSlateLocked() {
		t.Fatal("no slate")
	}
	tl.ingest(&ownedSegment{ext: "ts", dur: 1500 * time.Millisecond, data: origin.b})
	for i, want := range []int64{211 * 90000, 213 * 90000} {
		got, ok := dvrTSTiming(tl.window[2+i].data, tl.window[2+i].dur)
		if !ok || got.firstPTS != want {
			t.Fatalf("segment %d: %d, want %d", 2+i, got.firstPTS, want)
		}
	}
	encrypted := &ownedSegment{ext: "ts", dur: 1500 * time.Millisecond, data: origin.b, key: ownedKey{method: "AES-128"}}
	tl.ingest(encrypted)
	if !bytes.Equal(encrypted.data, original) {
		t.Fatal("rewrote encrypted input")
	}
	if !tl.publishSlateLocked() || !bytes.Equal(tl.window[5].data, clip.data) {
		t.Fatal("used encrypted input as a clock")
	}

	// The provider join, card and return have continuous clocks. The
	// next card follows encrypted media and cannot carry its clock.
	check := func(caps core.ClientCaps, want ...int64) {
		t.Helper()
		body, _ := tl.renderSnapshot(func(int64, string) string { return "cut.ts" }, func(name string) string { return name }, caps, 0)
		_, cuts := parseOwned(t, body)
		if len(cuts) != len(want) {
			t.Fatalf("unexpected window: %s", body)
		}
		for i, cut := range cuts {
			if cut.discSeq != want[i] {
				t.Fatalf("%s cut %d: discontinuity sequence %d, want %d", caps.Product, cut.seq, cut.discSeq, want[i])
			}
		}
	}
	android := core.ClientCaps{Protocol: "plex", Product: "Plex for Android (TV)"}
	check(plexTV, 0, 0, 0, 0, 0, 1)
	check(android, 0, 1, 2, 3, 3, 4)
	for range 4 {
		tl.unlistOldestLocked()
	}
	check(plexTV, 0, 1)
	check(android, 3, 4)
	if tl.discSeq != 3 || !tl.history[1].disc || !tl.history[2].disc || !tl.history[3].disc {
		t.Fatal("viewer changed the recorded discontinuities")
	}
}

// The priming frame of an encoder can precede the first video frame. The
// preceding cut's last audio PES may contain several complete AAC frames.
func TestTSJoinCountsAudioFramesInLastPacket(t *testing.T) {
	sound, ok := silenceFor(audioFormat{pid: 0x101, codec: "aac", rate: 48000, channels: 2}, time.Second)
	if !ok {
		t.Fatal("missing AAC fixture")
	}
	const unit = 1920 // 1024 samples at 48 kHz
	piece := func(pts, audio int64) *ownedSegment {
		g := tsGen{cc: map[int]byte{}}
		b := g.psi()
		b = append(b, g.pkt(0x100, true, pcrField(pts-63000), pesHeader(0xe0, pts, pts))...)
		pes := append(pesHeader(0xc0, audio, audio), bytes.Repeat(sound.unit, 3)...)
		b = append(b, g.pkt(0x101, true, nil, pes)...)
		return &ownedSegment{ext: "ts", data: b, dur: time.Second}
	}
	now := time.Unix(1000000, 0)
	tl := newOwnedTimeline("aac", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, nil)
	tl.expectStart(1, time.Second)
	tl.ingest(piece(90000, 180000-2*unit-960))
	next := piece(126000, 126000-unit)
	next.disc = true
	tl.ingest(next)
	first, ok := dvrPESTiming(next.data, "audio", time.Second)
	if !ok || first.firstPTS != 180000+unit-960 {
		t.Fatalf("audio starts at %d, want %d", first.firstPTS, 180000+unit-960)
	}
	_, prev := dvrTransportPiece(tl.window[0].data, time.Second, nil, false)
	replay, _ := dvrTransportPiece(next.data, time.Second, prev, true)
	if !bytes.Equal(replay, next.data) {
		t.Fatal("DVR undid the audio join")
	}
}

// Include the priming frame when checking the audio end. A repeated
// screen starts again exactly one video cut later.
func TestLoopedSlateAACFitsCut(t *testing.T) {
	m, _ := steadyBridgeTestManager(t)
	s := testService(t, Options{Transcoder: m})
	for _, rate := range []int{44100, 48000} {
		clip, err := s.encodeSlate(t.Context(), Channel{ID: "test"}, slateProfile{
			container: "ts", video: "h264", width: 320, height: 180, fps: 24,
			audio: "aac", sampleRate: rate, channels: 2, segment: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		audio, ok := dvrPESTiming(clip.data, "audio", clip.dur)
		_, clock := dvrTransportPiece(clip.data, clip.dur, nil, false)
		if !ok || clock == nil || clock.AudioEndPTS == nil {
			t.Fatal("missing audio clock")
		}
		gap := audio.firstPTS + 180000 - *clock.AudioEndPTS
		if gap < 0 || gap > 1024*90000/int64(rate) {
			t.Errorf("%d Hz leaves %d ticks between repeats", rate, gap)
		}
	}
}

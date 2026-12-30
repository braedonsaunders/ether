package livetv

import (
	"bytes"
	"log/slog"
	"testing"
	"time"
)

func TestPassthroughFMP4JoinsFollowOpeningClock(t *testing.T) {
	m, _ := steadyBridgeTestManager(t)
	s := testService(t, Options{Transcoder: m})
	encode := func(rate int) *slateClip {
		c, err := s.encodeSlate(t.Context(), Channel{ID: "test"}, slateProfile{container: "fmp4", video: "h264", width: 320, height: 180, fps: 50, audio: "aac", sampleRate: rate, channels: 2, segment: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := encode(48000), encode(44100)
	now := time.Unix(1000000, 0)
	tl := newOwnedTimeline("test", slog.New(slog.DiscardHandler), func() time.Time { return now }, 0, func(slateProfile) *slateClip { return b })
	tl.expectStart(1, 2*time.Second)
	tl.addResource("first", a.init, "video/mp4")
	tl.addResource("second", b.init, "video/mp4")
	// Compare the whole fragment, including the original mfhd sequence.
	// The offset in seconds is identical for both tracks even when the
	// init change replaces the audio timescale.
	add := func(clip *slateClip, init string, from, want float64, disc, relay bool, key string) {
		t.Helper()
		seq := uint32(700 + len(tl.window))
		data := shiftFMP4(clip.data, clip.scales, from, seq)
		original := bytes.Clone(data)
		seg := &ownedSegment{ext: "m4s", mapRes: init, dur: clip.dur, disc: disc, rebase: relay, data: data, key: ownedKey{method: key}}
		tl.ingest(seg)
		if !bytes.Equal(data, original) || !bytes.Equal(seg.data, shiftFMP4(clip.data, clip.scales, want, seq)) {
			got, _ := mp4SegmentStartSeconds(clip.init, seg.data)
			t.Fatalf("cut %d decode time %.6f, want %.6f with original sequence and source", seq, got, want)
		}
		now = now.Add(clip.dur)
	}
	add(a, "first", 90, 90, false, false, "")
	add(a, "first", 92, 92, false, false, "")
	add(a, "first", 0, 94, true, false, "")
	add(a, "first", 2, 96, false, false, "")
	add(b, "second", 310, 98, false, true, "") // handoff to a relay with a different init
	if !tl.publishSlateLocked() {
		t.Fatal("missing slate")
	}
	if start, ok := mp4SegmentStartSeconds(b.init, tl.window[5].data); !ok || start != 100 {
		t.Fatalf("screen starts at %.6f", start)
	}
	add(b, "second", 312, 102, false, false, "")
	add(b, "second", 314, 314, false, false, "AES-128")
	add(b, "second", 0, 0, true, false, "")
}

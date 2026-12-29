package transcode

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveFillSilentOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := RawFormat{Width: 160, Height: 90, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
		fill := liveFill{fps: 25}
		defer fill.close()
		a := soundAlone{format: f, fill: &fill}
		d := continuousDecoder{alone: &a, liveInput: true}
		d.audioStart.Store(-1)
		p := &continuousProcess{ctx: t.Context()}
		aq := make(chan decoderBuffer)
		start := time.Now()
		sent := 0
		for i := range 25 * 60 * 10 {
			at := time.Duration(i) * 40 * time.Millisecond
			time.Sleep(time.Until(start.Add(at)))
			if skip, err := d.alignAudio(p, aq, nil, &a.pcm, at, 40*time.Millisecond); skip || err != nil {
				t.Fatal(err)
			}
			out := fill.next(RawFrame{Video: make([]byte, 160*90*3/2), PCM: a.take(), SourcePTS: at, SourcePTSValid: true}, time.Now())
			sent += len(out)
			for j := range out {
				out[j].ReleaseVideo()
			}
			if i == 249 && sent != 250 {
				t.Fatalf("after 10s: %d", sent)
			}
		}
		if sent != 25*60*10 {
			t.Fatalf("ten minutes of real-time identical pictures, empty PID: %d handed out and %d skipped", sent, fill.skipped)
		}
	})
}

func TestLiveFillEndsWithBurst(t *testing.T) {
	l := liveFill{fps: 25}
	defer l.close()
	at := time.Unix(0, 0)
	tick := func(delay time.Duration) int {
		at = at.Add(delay)
		out := l.next(RawFrame{Video: []byte{1}, PCM: []byte{0, 0}}, at)
		for i := range out {
			out[i].ReleaseVideo()
		}
		return len(out)
	}
	tick(0)
	for range 75 {
		if tick(time.Millisecond) != 0 {
			t.Fatal("old filler aired")
		}
	}
	if tick(40*time.Millisecond) != 1 || l.skipped != 75 {
		t.Fatalf("normal pace did not resume after 75 filler frames: skipped %d", l.skipped)
	}
}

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
			if i == 500 {
				time.Sleep(time.Second)
			}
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

func TestLiveFillSilentOpeningThenGaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fill := liveFill{fps: 25}
		defer fill.close()
		a := soundAlone{format: RawFormat{FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2}, fill: &fill}
		d := continuousDecoder{alone: &a, liveInput: true}
		d.audioStart.Store(-1)
		p := &continuousProcess{ctx: t.Context()}
		aq := make(chan decoderBuffer)
		var at time.Duration
		tick := func(delay time.Duration, picture byte) int {
			time.Sleep(delay)
			if skip, err := d.alignAudio(p, aq, nil, &a.pcm, at, 40*time.Millisecond); skip || err != nil {
				t.Fatal(err)
			}
			out := fill.next(RawFrame{Video: []byte{picture}, PCM: a.take(), SourcePTS: at, SourcePTSValid: true}, time.Now())
			for j := range out {
				out[j].ReleaseVideo()
			}
			at += 40 * time.Millisecond
			return len(out)
		}
		for i := range 50 {
			tick(40*time.Millisecond, byte(i))
		}
		for gap := range 3 {
			time.Sleep(8 * time.Second)
			fill.gap = 8 * time.Second // input timestamp hole reported before fps
			for range 200 {
				tick(time.Millisecond, 49)
			}
			tick(40*time.Millisecond, 50)
			if fill.skipped != (gap+1)*200 {
				t.Errorf("after gap %d: %v filler aired", gap+1, time.Duration((gap+1)*200-fill.skipped)*40*time.Millisecond)
			}
			for i := range 50 {
				tick(40*time.Millisecond, byte(i))
			}
		}
	})
}

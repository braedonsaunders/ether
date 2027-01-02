package transcode

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"
)

func TestLiveOpeningPicturesWithoutSound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &continuousProcess{ctx: ctx, done: make(chan struct{}), stderr: newTailBuffer(256)}
		aq, vq := make(chan decoderBuffer, 1), make(chan decoderBuffer, liveAudioStarved)
		for range cap(vq) {
			vq <- decoderBuffer{data: []byte{1}}
		}
		d := &continuousDecoder{alone: &soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}}}
		d.audioStart.Store(-1)
		time.AfterFunc(12*time.Second, func() { cancel(); close(p.done) })
		var pcm []byte
		skip, err := d.alignAudio(p, aq, vq, &pcm, 0, 40*time.Millisecond)
		if err != nil || skip || len(pcm) != d.alone.need() {
			t.Fatalf("channel lost while pictures waited: skip=%v sound=%d err=%v", skip, len(pcm), err)
		}
		for _, b := range pcm {
			if b != 0 {
				t.Fatal("expected silence")
			}
		}
		for range 25 {
			pcm = nil
			if skip, err = d.alignAudio(p, aq, vq, &pcm, 0, 40*time.Millisecond); err != nil || skip || len(pcm) != d.alone.need() {
				t.Fatal("lost picture before sound returned")
			}
		}
		pcm = nil
		d.audioStart.Store(int64(time.Second))
		real := make([]byte, d.alone.need())
		real[0] = 7
		aq <- decoderBuffer{data: real}
		if skip, err = d.alignAudio(p, aq, vq, &pcm, time.Second, 40*time.Millisecond); err != nil || skip || len(pcm) != len(real) || pcm[0] != 7 {
			t.Fatal("first real sound was not played")
		}
	})
}

func TestLiveEmptyAudioPID(t *testing.T) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ts, err := exec.CommandContext(ctx, e.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:d=20", "-f", "lavfi", "-i", "sine=sample_rate=48000:d=20", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-g", "25", "-c:a", "aac", "-mpegts_start_pid", "0x100", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Leave the audio stream in the program map, omit its packets.
	var media []byte
	for ; len(ts) >= 188; ts = ts[188:] {
		if int(ts[1]&31)<<8|int(ts[2]) != 0x101 {
			media = append(media, ts[:188]...)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		if _, err := w.Write(media); err == nil {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	f := RawFormat{Width: 160, Height: 90, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	d, err := e.m.StartDecoder(ctx, DecoderRequest{InputURL: srv.URL + "/live.ts", InputFormat: "mpegts", Format: f, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for i := range 13 * 25 {
		frame, err := d.Next(ctx)
		if err != nil || len(frame.Video) == 0 || len(frame.PCM) != 48000*4/25 {
			t.Fatalf("tick %d, video %d, PCM %d, err %v", i, len(frame.Video), len(frame.PCM), err)
		}
		frame.ReleaseVideo()
	}
}

func TestLiveOnePictureThenNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &continuousProcess{ctx: ctx, done: make(chan struct{}), stderr: newTailBuffer(256)}
		d := &continuousDecoder{alone: &soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}}}
		d.audioStart.Store(-1)
		time.AfterFunc(12*time.Second, func() { cancel(); close(p.done) })
		var pcm []byte
		began := time.Now()
		skip, err := d.alignAudio(p, make(chan decoderBuffer), make(chan decoderBuffer), &pcm, 0, 40*time.Millisecond)
		if skip || err != nil || len(pcm) != d.alone.need() || time.Since(began) > liveStarvedAfter {
			t.Fatalf("first picture held %v for silent input: %v", time.Since(began), err)
		}
	})
}

func TestLiveLateSoundKeepsPictures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &continuousProcess{ctx: t.Context()}
		aq, vq := make(chan decoderBuffer, 1), make(chan decoderBuffer)
		f := RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}
		a := soundAlone{format: f}
		d := &continuousDecoder{alone: &a}
		d.audioStart.Store(-1)
		for tick := 0; tick <= 95; tick++ {
			if tick == 75 {
				d.audioStart.Store(int64(3800 * time.Millisecond))
				real := make([]byte, a.need())
				real[0] = 7
				aq <- decoderBuffer{data: real}
			}
			if tick == 0 || d.silentOpening {
				skip, err := d.alignAudio(p, aq, vq, &a.pcm, time.Duration(tick)*40*time.Millisecond, 40*time.Millisecond)
				if err != nil || skip {
					t.Fatalf("lost picture %d: %v", tick, err)
				}
			}
			if len(a.pcm) < a.need() {
				t.Fatalf("empty sound at picture %d", tick)
			}
			if real := a.take()[0] == 7; real != (tick == 95) {
				t.Fatalf("sound out of time at picture %d", tick)
			}
		}
	})
}

func TestLiveAudioAfterBurst(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decoded   time.Duration
		start, at int
	}{
		{"six second burst", 800 * time.Millisecond, 0, 150},
		{"sound ahead", 800 * time.Millisecond, 75, 1},
		{"ordinary", 500 * time.Millisecond, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &continuousProcess{ctx: t.Context()}
				aq, vq := make(chan decoderBuffer, 170), make(chan decoderBuffer)
				a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}}
				d := &continuousDecoder{alone: &a}
				d.audioStart.Store(-1)
				time.AfterFunc(tc.decoded, func() {
					d.audioStart.Store(int64(tc.start) * int64(40*time.Millisecond))
					for n := tc.start; n <= 160; n++ {
						aq <- decoderBuffer{data: bytes.Repeat([]byte{byte(n + 1)}, 48000*4/25)}
					}
				})
				start := time.Now()
				for tick := 0; tick <= max(tc.at, tc.start); tick++ {
					if tick == tc.at {
						time.Sleep(time.Until(start.Add(tc.decoded)))
						synctest.Wait()
						d.newestVideo.Store(int64(6 * time.Second))
					}
					if tick == 0 || d.silentOpening {
						if skip, err := d.alignAudio(p, aq, vq, &a.pcm, time.Duration(tick)*40*time.Millisecond, 40*time.Millisecond); skip || err != nil {
							t.Fatalf("lost picture %d: %v", tick, err)
						}
					}
					want := byte(0)
					if tick >= max(tc.at, tc.start) {
						want = byte(tick + 1)
					}
					if len(a.pcm) < a.need() {
						t.Fatalf("short tick at %d", tick)
					}
					if got := a.take(); !bytes.Equal(got, bytes.Repeat([]byte{want}, len(got))) {
						t.Fatalf("picture %d, first byte %d want %d", tick, got[0], want)
					}
				}
			})
		})
	}
}

func TestLiveAudioStopsWhileTrimming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &continuousProcess{ctx: ctx, done: make(chan struct{}), stderr: newTailBuffer(256)}
		aq := make(chan decoderBuffer, 1)
		a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}, ticks: 25}
		d := &continuousDecoder{alone: &a, silentOpening: true}
		aq <- decoderBuffer{data: make([]byte, a.need())}
		time.AfterFunc(12*time.Second, func() { cancel(); close(p.done) })
		start := time.Now()
		skip, err := d.alignAudio(p, aq, nil, &a.pcm, time.Second, 40*time.Millisecond)
		if skip || err != nil || len(a.pcm) != a.need() || time.Since(start) > 40*time.Millisecond {
			t.Fatalf("picture held %s during trim: %v", time.Since(start), err)
		}
	})
}

func TestLiveUnrelatedAudioClock(t *testing.T) {
	for _, silent := range []bool{false, true} {
		a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}}
		d := continuousDecoder{alone: &a, silentOpening: silent}
		d.audioStart.Store(int64(3 * time.Hour))
		aq := make(chan decoderBuffer, 1)
		real := bytes.Repeat([]byte{7}, a.need())
		aq <- decoderBuffer{data: real}
		skip, err := d.alignAudio(&continuousProcess{ctx: t.Context()}, aq, nil, &a.pcm, time.Second, 40*time.Millisecond)
		if skip || err != nil || !bytes.Equal(a.pcm, real) {
			t.Fatalf("unrelated clock changed opening, silent=%v", silent)
		}
	}
}

func TestLiveSoundArrivesSteadilyBehindPicture(t *testing.T) {
	for _, burst := range []int{0, 150} {
		for _, lag := range []time.Duration{300 * time.Millisecond, 800 * time.Millisecond, 2500 * time.Millisecond} {
			t.Run(fmt.Sprintf("burst%d/%s", burst, lag), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := &continuousProcess{ctx: t.Context()}
					a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}}
					d := continuousDecoder{alone: &a}
					d.audioStart.Store(-1)
					aq := make(chan decoderBuffer, 250)
					const frame = 40 * time.Millisecond
					if skip, err := d.alignAudio(p, aq, nil, &a.pcm, 0, frame); skip || err != nil {
						t.Fatal(err)
					}
					a.take()
					start := time.Now()
					done := make(chan struct{})
					defer func() { <-done }()
					go func() {
						defer close(done)
						for n := 0; n <= burst+100; n++ {
							time.Sleep(time.Until(start.Add(lag + time.Duration(max(0, n-burst))*frame)))
							d.audioStart.Store(0)
							aq <- decoderBuffer{data: bytes.Repeat([]byte{byte(n + 1)}, 48000*4/25)}
						}
					}()
					for tick := 1; tick <= burst+100; tick++ {
						time.Sleep(time.Until(start.Add(time.Duration(max(0, tick-burst)) * frame)))
						synctest.Wait()
						if skip, err := d.alignAudio(p, aq, nil, &a.pcm, time.Duration(tick)*frame, frame); skip || err != nil {
							t.Fatalf("picture %d lost", tick)
						}
						got := a.take()[0]
						if got != 0 {
							if got != byte(tick+1) || time.Since(start) > max(2*time.Second, 2*lag+200*time.Millisecond) {
								t.Fatalf("picture %d sound %d after %s", tick, got, time.Since(start))
							}
							return
						}
					}
					t.Fatal("sound never caught the picture")
				})
			})
		}
	}
}
func TestLiveOpeningAudioStampLagsData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}, ticks: 150}
		d := continuousDecoder{alone: &a, silentOpening: true}
		d.audioStart.Store(-1)
		aq := make(chan decoderBuffer, 160)
		for n := 0; n < 160; n++ {
			aq <- decoderBuffer{data: bytes.Repeat([]byte{byte(n + 1)}, a.need())}
		}
		time.AfterFunc(80*time.Millisecond, func() { d.audioStart.Store(0) })
		for tick := 150; tick <= 152; tick++ {
			synctest.Wait()
			d.joinOpeningSound(t.Context(), aq, &a.pcm, time.Duration(tick)*40*time.Millisecond)
			if got := a.take()[0]; (tick < 152 && got != 0) || (tick == 152 && got != 153) {
				t.Errorf("picture %d first byte %d", tick, got)
			}
			time.Sleep(40 * time.Millisecond)
		}
	})
}

func TestLiveOpeningHoldStopsAndResumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}, ticks: 25}
		d := continuousDecoder{alone: &a, silentOpening: true}
		aq := make(chan decoderBuffer, 2)
		tick := func(n int) { aq <- decoderBuffer{data: bytes.Repeat([]byte{byte(n + 1)}, a.need())} }
		tick(0)
		tick(1)
		start := time.Now()
		d.joinOpeningSound(t.Context(), aq, &a.pcm, time.Second)
		if got := a.take()[0]; got != 0 || time.Since(start) != liveStarvedAfter {
			t.Fatalf("after stop %d at %s", got, time.Since(start))
		}
		time.Sleep(100 * time.Millisecond) // 700 ms without a new buffer
		start = time.Now()
		d.joinOpeningSound(t.Context(), aq, &a.pcm, 1040*time.Millisecond)
		if got := a.take()[0]; got != 0 || time.Since(start) != 0 {
			t.Fatal("waited again without data")
		}
		tick(2)
		tick(3)
		go func() {
			for n := 4; n <= 27; n++ {
				time.Sleep(40 * time.Millisecond)
				tick(n)
			}
		}()
		d.joinOpeningSound(t.Context(), aq, &a.pcm, 1080*time.Millisecond)
		if got := a.take()[0]; got != 28 || time.Since(start) > liveAlignLimit {
			t.Fatalf("after return %d at %s", got, time.Since(start))
		}
	})
}

// Interleave the original audio transport packets forty pictures late,
// keeping their original timestamps. Both streams share one input pipe.
func TestLiveDelayedSoundSingleTransport(t *testing.T) {
	for _, src := range []string{"testsrc2", "color"} {
		t.Run(src, func(t *testing.T) { testDelayedTransport(t, src, 40) })
	}
	t.Run("lag2.5s", func(t *testing.T) { testDelayedTransport(t, "testsrc2", 125) })
}
func testDelayedTransport(t *testing.T, src string, lag int) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	ts, err := exec.CommandContext(ctx, e.ffmpeg, "-v", "error", "-f", "lavfi", "-i", src+"=size=1920x1080:rate=50:d=8", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000:d=8", "-af", "volume=enable='between(t,3,4)':volume=0", "-c:v", "libx264", "-preset", "ultrafast", "-threads", "2", "-bf", "0", "-g", "50", "-c:a", "aac", "-pes_payload_size", "0", "-mpegts_start_pid", "0x100", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	var packets [530][]byte
	picture := 0
	for ; len(ts) >= 188; ts = ts[188:] {
		pid := int(ts[1]&31)<<8 | int(ts[2])
		if pid == 0x100 && ts[1]&64 != 0 {
			picture++
		}
		at := picture
		if pid == 0x101 {
			at += lag
		}
		packets[at] = append(packets[at], ts[:188]...)
	}
	if picture != 400 {
		t.Fatalf("pictures %d", picture)
	}
	for _, burst := range []int{0, 100} {
		t.Run(fmt.Sprintf("burst%d", burst), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				start := time.Now()
				for i, b := range packets {
					if i > burst {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(time.Until(start.Add(time.Duration(i-burst) * 20 * time.Millisecond))):
						}
					}
					if _, err := w.Write(b); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			f := RawFormat{Width: 1920, Height: 1080, FPSNum: 50, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			d, err := e.m.StartDecoder(ctx, DecoderRequest{InputURL: srv.URL + "/late.ts", InputFormat: "mpegts", Format: f, Live: true})
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			first, back := -1, -1
			var startPTS time.Duration
			var prev []byte
			distinct, run, longest := 0, 0, 0
			for tick := range 260 {
				frame, err := d.Next(ctx)
				if err != nil {
					t.Fatalf("picture %d: %v %.350s", tick, err, d.(*continuousDecoder).Diagnostics())
				}
				if lag == 125 {
					if !bytes.Equal(prev, frame.Video) {
						distinct++
						run = 0
						prev = append(prev[:0], frame.Video...)
					}
					run++
					longest = max(longest, run)
				}
				if tick == 0 {
					startPTS = frame.SourcePTS
				}
				mediaTick := int((frame.SourcePTS - startPTS) / (20 * time.Millisecond))
				loud := false
				for i := 1; i < len(frame.PCM); i += 2 {
					if v := int8(frame.PCM[i]); v > 4 || v < -4 {
						loud = true
						break
					}
				}
				frame.ReleaseVideo()
				if loud && first < 0 {
					first = tick
				}
				if loud && mediaTick > 165 && back < 0 {
					back = mediaTick
				}
			}
			t.Logf("sound at %d, 4s marker at %d, distinct %d longest %d", first, back, distinct, longest)
			if lag == 125 && (longest > 10 || distinct < 50) {
				t.Errorf("only %d changes, longest hold %d", distinct, longest)
			}
			if first < 0 || first > 140 || back < 198 || back > 202 {
				t.Errorf("late or unaligned sound: first=%d marker=%d", first, back)
			}
		})
	}
}

func TestLiveOpeningExhaustedHoldStillPlaysSound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := soundAlone{format: RawFormat{SampleRate: 48000, Channels: 2, FPSNum: 25, FPSDen: 1}, ticks: 150}
		d := continuousDecoder{alone: &a, silentOpening: true, lastSound: time.Now(), catchUntil: time.Now().Add(-time.Millisecond)}
		aq := make(chan decoderBuffer, 1)
		aq <- decoderBuffer{data: bytes.Repeat([]byte{7}, a.need())}
		d.joinOpeningSound(t.Context(), aq, &a.pcm, 6*time.Second)
		if d.silentOpening || a.take()[0] != 7 {
			t.Fatal("flowing sound discarded after the only hold")
		}
	})
}

func TestLiveSoundBehindFullPictureQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := soundAlone{format: RawFormat{Width: 1920, Height: 1080, SampleRate: 48000, Channels: 2, FPSNum: 50, FPSDen: 1}, ticks: 40}
		aq, vq := make(chan decoderBuffer, 2), make(chan decoderBuffer, 8)
		d := continuousDecoder{alone: &a, silentOpening: true, vq: vq}
		go func() {
			for i := 0; i <= 40; i++ {
				select {
				case vq <- decoderBuffer{data: []byte{byte(i)}}:
				case <-ctx.Done():
					return
				}
				select {
				case aq <- decoderBuffer{data: bytes.Repeat([]byte{byte(i + 1)}, 48000*4/50)}:
				case <-ctx.Done():
					return
				}
			}
		}()
		synctest.Wait()
		d.joinOpeningSound(ctx, aq, &a.pcm, 800*time.Millisecond)
		if got := a.take()[0]; got != 41 {
			t.Fatalf("got sound %d with %d pictures waiting", got, len(vq))
		}
	})
}

func TestLiveInterleaveBound(t *testing.T) {
	f := RawFormat{Width: 3840, Height: 2160, FPSNum: 50, FPSDen: 1}
	d := continuousDecoder{alone: &soundAlone{format: f}}
	defer func() {
		for _, release := range d.interleave {
			release()
		}
	}()
	// Model the charge at full size without allocating 300 different pictures.
	data := make([]byte, f.Width*f.Height*3/2)
	for i := range liveInterleaveTicks {
		if more := d.keepAhead(decoderBuffer{data: data}); more != (i+1 < liveInterleaveTicks) {
			t.Fatalf("limit at %d", i)
		}
	}
	size := 0
	for _, b := range d.kept[0] {
		size += len(b.data)
	}
	if size > 128<<20 || size > liveKeptBytes+len(d.interleave)*len(data) {
		t.Fatalf("held %d bytes with %d extra slots", size, len(d.interleave))
	}
	for i := range liveInterleaveTicks {
		b, err := d.receive(nil, nil, nil, false, liveVideoStarved)
		if err != nil || len(b.data) != len(data) {
			t.Fatalf("tick %d lost", i)
		}
	}
}

func TestLiveCatchUpReturnsLookahead(t *testing.T) {
	f := RawFormat{Width: 1920, Height: 1080}
	d := continuousDecoder{alone: &soundAlone{format: f}}
	defer func() {
		for _, release := range d.interleave {
			release()
		}
	}()
	before := rawLookaheadBytes.Load()
	data := make([]byte, f.Width*f.Height*3/2)
	for range 12 {
		d.keepAhead(decoderBuffer{data: data})
	}
	if len(d.interleave) == 0 {
		t.Skip("no shared lookahead available")
	}
	for len(d.kept[0]) > 0 {
		if _, err := d.receive(nil, nil, nil, false, liveVideoStarved); err != nil {
			t.Fatal(err)
		}
	}
	if got := rawLookaheadBytes.Load() - before; got != 0 || len(d.interleave) != 0 {
		t.Errorf("drained decoder still holds %d bytes before close", got)
	}
}

func TestLiveCatchUpSpacing(t *testing.T) {
	f := RawFormat{Width: 2048, Height: 1080}
	d := continuousDecoder{alone: &soundAlone{format: f, fill: &liveFill{}}}
	defer func() {
		for _, release := range d.interleave {
			release()
		}
	}()
	size := f.Width * f.Height * 3 / 2
	data := make([]byte, size+125)
	for i := range 125 {
		data[i] = byte(i)
		d.keepAhead(decoderBuffer{data: data[i : i+size]})
	}
	if liveKeptBytes/size+len(d.interleave) < 40 {
		t.Skip("shared slots busy")
	}
	last := -1
	for i, b := range d.kept[0] {
		if b.data == nil {
			continue
		}
		if i-last > 4 || last < 0 && i != 0 {
			t.Fatalf("gap from %d to %d", last, i)
		}
		last = i
	}
	if last != 124 {
		t.Fatal("last picture missing")
	}
	for tick := range 125 {
		want, dist := -1, 126
		for i := 0; i < 125; i++ {
			if i >= tick && d.kept[0][i-tick].data != nil {
				want, dist = i, i-tick
				break
			}
		}
		if tick-last <= dist && last <= tick {
			want = last
		}
		if d.kept[0][0].data != nil {
			last = tick
		}
		b, err := d.receive(nil, nil, nil, false, liveVideoStarved)
		if b.held != (want != tick) {
			t.Errorf("tick %d from %d: held=%t", tick, want, b.held)
		}
		if err != nil || int(b.data[0]) != want {
			t.Fatalf("tick %d got %d want %d", tick, b.data[0], want)
		}
		d.alone.fill.prev.Video = b.data
	}
}

// Use a real empty PID. Leave a hole in both the HTTP delivery and the
// source PTS, resuming at a keyframe. Let FFmpeg decide the filler cadence.
func TestLiveEmptyAudioTransportGap(t *testing.T) {
	checkEmptyTransport(t, "testsrc2=", 250, 450, 8*time.Second)
}

func TestLiveEmptyAudioStillBatches(t *testing.T) {
	checkEmptyTransport(t, "color=black:", 150, 150, 6*time.Second)
}

func checkEmptyTransport(t *testing.T, pattern string, cut, resume int, wait time.Duration) {
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ts, err := exec.CommandContext(ctx, e.ffmpeg, "-v", "error", "-f", "lavfi", "-i", pattern+"size=160x90:rate=25:d=30", "-f", "lavfi", "-i", "sine=sample_rate=48000:d=30", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", "-g", "25", "-sc_threshold", "0", "-c:a", "aac", "-mpegts_start_pid", "0x100", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	var before, after []byte
	n := -1
	for ; len(ts) >= 188; ts = ts[188:] {
		pid := int(ts[1]&31)<<8 | int(ts[2])
		if pid == 0x101 {
			continue
		}
		if pid == 0x100 && ts[1]&64 != 0 {
			n++
		}
		switch {
		case n < cut:
			before = append(before, ts[:188]...)
		case n >= resume:
			after = append(after, ts[:188]...)
		}
	}
	pause := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		if _, err := w.Write(before); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-pause:
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(wait):
		}
		if _, err := w.Write(after); err == nil {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer srv.Close()
	f := RawFormat{Width: 160, Height: 90, FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	d, err := e.m.StartDecoder(ctx, DecoderRequest{InputURL: srv.URL + "/gap.ts", InputFormat: "mpegts", Format: f, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var first time.Duration
	for i := range 550 {
		fr, err := d.Next(ctx)
		if err != nil {
			t.Fatalf("picture %d: %v", i, err)
		}
		if i == 0 {
			first = fr.SourcePTS
			close(pause)
		}
		elapsed := fr.SourcePTS - first
		fr.ReleaseVideo()
		if elapsed >= 20*time.Second {
			skipped := d.(*continuousDecoder).fillSkipped.Load()
			t.Logf("20 s of source in %d ticks, %d skipped", i, skipped)
			if cut == resume {
				if i != 500 || skipped != 0 {
					t.Errorf("continuous timestamps: got %d of 500 ticks and %d skipped", i, skipped)
				}
			} else if i > 312 || i < 288 {
				t.Errorf("wanted about 300 ticks with an eight-second gap, got %d", i)
			}
			return
		}
	}
	t.Fatal("no picture after the gap")
}

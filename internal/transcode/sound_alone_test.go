package transcode

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The provider goes on with the sound and sends no picture for seven seconds. Whoever
// watches hears it go on, with the last picture. When pictures come again, each stands at
// its own sound, and nothing is heard twice.
func TestTheSoundGoesOnWithoutAPicture(t *testing.T) {
	const fps, from, until, frames = 25, 3 * 25, 10 * 25, 14 * 25
	e := newRealEnv(t, WithoutHWDetection())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	// The brightness is the number of the picture, the pitch changes every second.
	film, err := exec.CommandContext(ctx, e.ffmpeg, "-v", "error",
		"-f", "lavfi", "-i", "color=black:s=160x90:r=25:d=14,geq=lum='20+mod(N,50)*4':cb=128:cr=128",
		"-f", "lavfi", "-i", "aevalsrc='0.4*sin(2*PI*if(mod(floor(t),2),2000,250)*t)':s=48000:c=stereo:d=14",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "4", "-bf", "0", "-g", "25", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-mpegts_start_pid", "0x100", "-f", "mpegts", "-").Output()
	if err != nil {
		t.Fatal(err)
	}
	type packet struct {
		data    []byte
		at      int // of the sound or picture it belongs to, in pictures
		picture bool
		starts  bool
	}
	var packets []packet
	at, pictures, first := 0, -1, uint64(0)
	for ; len(film) >= 188; film = film[188:] {
		p := film[:188]
		pid, starts := int(p[1]&0x1f)<<8|int(p[2]), p[1]&0x40 != 0
		if starts && pid >= 0x100 && pid <= 0x101 {
			body := p[4:]
			if p[3]&0x20 != 0 {
				body = body[1+int(body[0]):]
			}
			b := body[9:]
			pts := uint64(b[0]>>1&7)<<30 | uint64(b[1])<<22 | uint64(b[2]>>1)<<15 | uint64(b[3])<<7 | uint64(b[4]>>1)
			if first == 0 {
				first = pts
			}
			if pid == 0x101 {
				at = max(at, int(int64(pts-first)*fps/90000))
			} else {
				pictures++
			}
		}
		if pid == 0x100 && pictures >= from && pictures < until {
			continue
		}
		packets = append(packets, packet{data: slices.Clone(p), at: at, picture: pid == 0x100, starts: starts})
	}
	var all, full atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		for _, p := range packets { // at twice the speed
			time.Sleep(time.Until(start.Add(time.Duration(p.at) * time.Second / fps / 2)))
			if p.picture && p.starts {
				if n := all.Add(1) - 1; n%25 == 0 {
					full.Add(1)
				}
			}
			if _, err := w.Write(p.data); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	format := RawFormat{Width: 160, Height: 90, FPSNum: fps, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	dec, err := e.m.StartDecoder(ctx, DecoderRequest{InputURL: srv.URL + "/live.ts", InputFormat: "mpegts", Format: format, Live: true, PoolVideo: true,
		PicturesIn: func() (PictureCount, bool) { return PictureCount{All: all.Load(), Full: full.Load()}, true }})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	base, last, alone := time.Duration(-1), time.Duration(0), 0
	for range frames - 2*fps { // the end stays in ffmpeg
		f, err := dec.Next(ctx)
		if err != nil {
			t.Fatalf("after %s: %v", last, err)
		}
		if base < 0 {
			base = f.SourcePTS
		} else if step := f.SourcePTS - last; step != time.Second/fps {
			t.Fatalf("after %s comes %s", last-base, f.SourcePTS-base)
		}
		last = f.SourcePTS
		n := int((last - base + time.Second/fps/2) * fps / time.Second)
		if n >= from && n < until && all.Load() <= from {
			alone++ // before any picture was back
		}
		// ffmpeg keeps the last few to itself until more come.
		got, want := int(f.Video[80*45+80]), 20+n%50*4
		if stands := got >= 20+(from-12)%50*4 && got <= 21+(from-1)%50*4; n >= from-12 && n < until && stands {
			want = got
		}
		if got < want-1 || got > want+1 {
			t.Fatalf("at picture %d stands %d, want %d", n, got, want)
		}
		crossings := 0
		for i := 4; i < len(f.PCM); i += 4 {
			if (int16(uint16(f.PCM[i])|uint16(f.PCM[i+1])<<8) < 0) != (int16(uint16(f.PCM[i-4])|uint16(f.PCM[i-3])<<8) < 0) {
				crossings++
			}
		}
		if edge := n % fps; edge > 1 && edge < fps-2 && (crossings > 60) != (n/fps%2 == 1) {
			t.Fatalf("at picture %d stands other sound: %d crossings", n, crossings)
		}
		f.ReleaseVideo()
	}
	if alone < 2*fps {
		t.Fatalf("only %d ticks of sound came while the picture was away", alone)
	}
}

// A picture that is only late is not given up: the reserve covers it. Half a second of
// stillness that was joined before comes first.
func TestTheSoundWaitsForALatePicture(t *testing.T) {
	for _, tc := range []struct {
		late  time.Duration
		alone bool
	}{{2500 * time.Millisecond, false}, {5 * time.Second, true}} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer func() { cancel(); time.Sleep(time.Second) }()
			format := RawFormat{FPSNum: 25, FPSDen: 1, SampleRate: 48000, Channels: 2}
			fill := liveFill{fps: 25, prev: RawFrame{Video: []byte{7}}, pending: []RawFrame{{Video: []byte{7}, PCM: []byte{1}, SourcePTS: time.Second}}}
			d := &continuousDecoder{continuousProcess: &continuousProcess{ctx: ctx, cancel: cancel, done: make(chan struct{}), stderr: &tailBuffer{}},
				frames: make(chan RawFrame, 1000), picturesIn: func() (PictureCount, bool) { return PictureCount{}, true },
				alone: &soundAlone{format: format, fill: &fill, at: time.Second}}
			vq, aq := make(chan decoderBuffer, 8), make(chan decoderBuffer, 32)
			go func() {
				for ctx.Err() == nil {
					d.reads[1].Add(1)
					select {
					case aq <- decoderBuffer{data: make([]byte, 1920*4)}:
					case <-ctx.Done():
					}
					time.Sleep(40 * time.Millisecond)
				}
			}()
			time.AfterFunc(tc.late, func() { vq <- decoderBuffer{data: []byte{1}} })
			if _, err := d.receive(d.continuousProcess, vq, aq, true, liveVideoStarved); err != nil {
				t.Fatal(err)
			}
			if n := len(d.frames); (n > 0) != tc.alone || tc.alone && (n < 100 || d.alone.filled != n-1) {
				t.Fatalf("%v late: %d ticks went on without it, %d noted", tc.late, n, d.alone.filled)
			}
			if tc.alone {
				if f := <-d.frames; len(f.PCM) != 1 || f.HeldPicture {
					t.Fatal("what was joined before comes later")
				}
				if f := <-d.frames; f.SourcePTS != 1040*time.Millisecond || !f.SourcePTSValid || f.Video[0] != 7 || !f.HeldPicture {
					t.Fatalf("the first tick without a picture: %+v", f)
				}
			}
		})
	}
}

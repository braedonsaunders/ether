package livetv

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	soundTwo = 0x102
	second   = tsClockHz
)

// holeFeed is a provider's stream: what it sent, and what came out of the splicer.
type holeFeed struct {
	*tsGen
	c    *clockedFeed
	as   *clockedFeed // the same without the cure
	sent []byte
	pmt  []byte // for a program that isn't one picture and one sound
}

func (f *holeFeed) feed(b []byte, after time.Duration) {
	f.sent = append(f.sent, b...)
	f.c.feed(b, after)
	f.as.s.running = -1 << 30
	f.as.feed(b, after)
}

// burst is a second of picture and sound at once, without what drop names.
func (f *holeFeed) burst(after time.Duration, drop func(i int) bool) {
	var b []byte
	for i := range 25 {
		p := f.picture()
		if drop != nil && drop(i) {
			p = without(p, 0x100)
		}
		b = append(b, p...)
	}
	f.feed(b, after)
}

// picture is one frame with its sound, 40 ms.
func (f *holeFeed) picture() []byte {
	key := f.frame%f.gop == 0
	b := f.next()
	if key && f.pmt != nil {
		b = append(f.tables(), without(without(b, 0), 0x1000)...)
	}
	return b
}

func (f *holeFeed) tables() []byte {
	return append(without(f.psi(), 0x1000), f.pkt(0x1000, true, nil, psiSection(2, append([]byte{0, 1, 0xc1, 0, 0, 0xe1, 1, 0xf0, 0}, f.pmt...)))...)
}

func (f *holeFeed) run(pictures int, first time.Duration) {
	for range pictures {
		f.feed(f.picture(), first)
		first = 40 * time.Millisecond
	}
}

func (f *holeFeed) other(pid int, at int64) []byte {
	return f.pkt(pid, true, nil, append(pesHeader(0xc1, at, at), 0xff, 0xf1))
}

func waitsForNothing(t *testing.T, f *holeFeed) {
	if !bytes.Equal(f.c.out, f.as.out) || len(f.c.s.waiting) > 0 {
		t.Errorf("%d packets wait for the next burst", len(f.c.s.waiting)/tsPacket)
	}
}

// A provider that comes back after a silence without what it left out has a clock that jumped.
// All its streams go on where they ended, by the same step. The silence says how much can be
// missing, and a picture that ran until then where it goes on. Everything else is passed on as
// it was sent, byte for byte.
func TestOnlyASilenceClosesAHole(t *testing.T) {
	picture, sound, sound2 := []byte{0x1b, 0xe1, 0, 0xf0, 0}, []byte{0x0f, 0xe1, 1, 0xf0, 0}, []byte{0x0f, 0xe1, 2, 0xf0, 0}
	for _, tc := range []struct {
		name  string
		start int64
		pmt   []byte
		send  func(f *holeFeed)
		now   func(t *testing.T, f *holeFeed) // before anything more comes
		cut   time.Duration
	}{
		{name: "7 s", cut: 7 * time.Second, send: func(f *holeFeed) { f.run(100, 0); f.dts += 7 * second; f.run(100, 7*time.Second) }},
		{name: "12 s", cut: 12 * time.Second, send: func(f *holeFeed) { f.run(100, 0); f.dts += 12 * second; f.run(100, 12*time.Second) }},
		{name: "7 s, and the clock starts anew within them", start: tsWrap - 6*second, cut: 7 * time.Second, send: func(f *holeFeed) {
			f.run(100, 0)
			f.dts = (f.dts + 7*second) % tsWrap
			f.run(100, 7*time.Second)
		}},
		{name: "7 s, and the rest of a picture and a clock come first", cut: 7 * time.Second, send: func(f *holeFeed) {
			f.run(100, 0)
			f.dts += 7 * second
			f.feed(f.pkt(0x100, false, pcrField(f.dts-63000), make([]byte, 100)), 7*time.Second)
			f.feed(f.pkt(0x100, false, pcrField(f.dts-63000), nil), 10*time.Millisecond)
			f.run(100, 10*time.Millisecond)
		}},
		{name: "7 s, and a second sound that runs 5 s ahead comes first", pmt: slices.Concat(picture, sound, sound2), cut: 7 * time.Second, send: func(f *holeFeed) {
			for i := range 200 {
				after := 40 * time.Millisecond
				if i == 100 {
					f.dts += 7 * second
					after = 7 * time.Second
				}
				f.feed(append(f.other(soundTwo, f.dts+5*second), f.picture()...), after)
			}
		}},
		{name: "7 s, and the sound is a tick earlier than before", cut: 7 * time.Second, send: func(f *holeFeed) {
			f.run(100, 0)
			f.dts += 7 * second
			f.audioLead = -1
			f.run(100, 7*time.Second)
		}},
		{name: "7 s in the middle of a packet with a clock", cut: 7 * time.Second, send: func(f *holeFeed) {
			f.run(100, 0)
			b := f.pkt(0x100, false, pcrField(f.dts-64800), make([]byte, 100))
			f.feed(b[:100], 10*time.Millisecond)
			f.dts += 7 * second
			f.feed(b[100:], 7*time.Second)
			f.run(100, 10*time.Millisecond)
		}},
		{name: "a hole of 20 s after a silence of 7 s", cut: 7 * time.Second, send: func(f *holeFeed) { f.run(100, 0); f.dts += 20 * second; f.run(100, 7*time.Second) }},

		{name: "7 s, and the sound comes first", cut: 7 * time.Second, send: func(f *holeFeed) {
			f.run(100, 0)
			f.dts += 7 * second
			f.feed(f.other(0x101, f.dts-3600), 7*time.Second)
			f.run(100, 10*time.Millisecond)
		}},

		{name: "3 s without a picture, and all the sound at once", send: func(f *holeFeed) {
			f.run(101, 0)
			f.burst(3*time.Second, func(int) bool { return true })
			f.burst(0, func(int) bool { return true })
			f.burst(0, func(i int) bool { return i < 24 })
			f.run(50, 40*time.Millisecond)
		}},
		{name: "bursts of 2 s, and in one 1.5 s of picture are missing", send: func(f *holeFeed) {
			for i := range 6 {
				f.burst(2*time.Second, func(p int) bool { return i == 3 })
				f.burst(0, func(p int) bool { return i == 3 && p < 12 })
			}
		}},
		{name: "bursts of 2 s, and from one on a picture every 3 s", send: func(f *holeFeed) {
			n := 0
			for i := range 12 {
				still := func(int) bool { n++; return i >= 3 && n%75 != 0 }
				f.burst(2*time.Second, still)
				f.burst(0, still)
			}
		}},
		{name: "a new connection falls silent at its second picture", send: func(f *holeFeed) {
			f.run(100, 0)
			f.c.s.reconnect(false)
			f.as.s.reconnect(false)
			f.frame = 0
			f.run(3, 40*time.Millisecond)
			f.dts += 7 * second
			f.run(100, 7*time.Second)
		}},
		{name: "a picture channel becomes a radio on another PID", send: func(f *holeFeed) {
			f.run(100, 0)
			f.pmt = sound2
			b := f.tables()
			for i := range int64(50) {
				b = append(b, f.other(soundTwo, f.dts+7*second+i*1920)...)
			}
			f.feed(b, 3*time.Second)
		}, now: waitsForNothing},
		{name: "a picture channel becomes a radio on the picture's PID", send: func(f *holeFeed) {
			f.run(100, 0)
			var b []byte
			for i := range int64(50) {
				if i == 5 {
					f.pmt = []byte{0x0f, 0xe1, 0, 0xf0, 0}
					b = append(b, f.tables()...)
				}
				b = append(b, f.other(0x100, f.dts+7*second+i*1920)...)
			}
			f.feed(b, 3*time.Second)
		}, now: waitsForNothing},
		{name: "a picture channel names a radio, and pauses then", send: func(f *holeFeed) {
			f.run(100, 0)
			f.pmt = sound2
			f.feed(f.tables(), 40*time.Millisecond)
			var b []byte
			for i := range int64(50) {
				b = append(b, f.other(soundTwo, f.dts+i*1920)...)
			}
			f.feed(b, 3*time.Second)
		}, now: waitsForNothing},
		{name: "a picture channel names a radio, and pauses within the table", send: func(f *holeFeed) {
			f.run(100, 0)
			f.pmt = sound2
			b := f.tables()
			f.feed(b[:tsPacket+100], 40*time.Millisecond)
			b = b[tsPacket+100:]
			for i := range int64(50) {
				b = append(b, f.other(soundTwo, f.dts+i*1920)...)
			}
			f.feed(b, 3*time.Second)
		}, now: waitsForNothing},
		{name: "7 s in the middle of a packet, and its end comes in two parts", send: func(f *holeFeed) {
			f.run(100, 0)
			b := f.pkt(0x100, false, pcrField(f.dts-64800), make([]byte, 100))
			f.feed(b[:100], 10*time.Millisecond)
			f.dts += 7 * second
			f.feed(b[100:120], 7*time.Second)
			f.feed(b[120:], 10*time.Millisecond)
			f.run(100, 10*time.Millisecond)
		}},
		{name: "a picture channel sends sound it doesn't name", send: func(f *holeFeed) {
			f.run(100, 0)
			f.feed(f.other(0x105, f.dts+7*second), 3*time.Second)
		}, now: waitsForNothing},

		{name: "7 s that are sent afterwards", send: func(f *holeFeed) { f.run(100, 0); f.run(100, 7*time.Second) }},
		{name: "bursts of 6 s", send: func(f *holeFeed) {
			for range 5 {
				f.feed(nil, 6*time.Second)
				for range 150 {
					f.feed(f.picture(), 0)
				}
			}
		}},
		{name: "a jump without a silence", send: func(f *holeFeed) { f.run(100, 0); f.dts += 7 * second; f.run(100, 40*time.Millisecond) }},
		{name: "25 pictures a second, then 50", send: func(f *holeFeed) {
			f.run(100, 0)
			for range 100 {
				f.feed(f.picture(), 20*time.Millisecond)
				f.dts -= 1800
			}
		}},
		{name: "a picture alone, one every 3 s", pmt: picture, send: func(f *holeFeed) {
			for i := range 1500 {
				if b := f.picture(); i%75 == 0 {
					f.feed(without(b, 0x101), 3*time.Second)
				}
			}
		}},
		{name: "sound with a picture every 3 s, in bursts", send: func(f *holeFeed) {
			for i := range 1500 {
				after := time.Duration(0)
				if i%25 == 0 {
					after = 2 * time.Second
				}
				b := f.picture()
				if i%75 != 0 {
					b = without(b, 0x100)
				}
				f.feed(b, after)
			}
		}},
		{name: "a picture that had stopped before", send: func(f *holeFeed) {
			f.run(100, 0)
			for range 100 {
				f.feed(without(f.picture(), 0x100), 40*time.Millisecond)
			}
			f.dts += 7 * second
			f.run(100, 7*time.Second)
		}},
		{name: "a second sound begins 5 s ahead after a pause", pmt: slices.Concat(picture, sound, sound2), send: func(f *holeFeed) {
			for i := range 300 {
				after := time.Duration(0)
				if i%50 == 0 {
					after = 2 * time.Second
				}
				at, b := f.dts+5*second, f.picture()
				if i >= 100 {
					b = append(f.other(soundTwo, at), b...)
				}
				f.feed(b, after)
			}
		}},
		{name: "a radio of which 7 s are missing", pmt: sound, send: func(f *holeFeed) {
			for i := range 200 {
				after := 40 * time.Millisecond
				if i == 100 {
					f.dts += 7 * second
					after = 7 * time.Second
				}
				f.feed(without(f.picture(), 0x100), after)
			}
		}},
		{name: "a radio that names another sound, in bursts", pmt: sound, send: func(f *holeFeed) {
			for burst := range 10 {
				if burst == 5 {
					f.pmt = sound2
				}
				for i := range 50 {
					after, b := time.Duration(0), []byte(nil)
					if i == 0 {
						after, b = 2*time.Second, f.tables()
					}
					if burst < 5 {
						b = append(b, f.other(0x101, f.dts)...)
					} else {
						b = append(b, f.other(soundTwo, f.dts+2*second)...)
					}
					f.dts += 3600
					f.feed(b, after)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &holeFeed{tsGen: &tsGen{cc: map[int]byte{}, dts: max(tc.start, second), gop: 25}, c: newClockedFeed(), as: newClockedFeed(), pmt: tc.pmt}
			tc.send(f)
			if tc.now != nil {
				tc.now(t, f)
			}
			f.feed(f.picture(), time.Second) // so nothing is held back any more
			out := f.c.out
			if len(out) != len(f.as.out) {
				t.Fatalf("%d packets came through, %d without the cure", len(out)/tsPacket, len(f.as.out)/tsPacket)
			}
			if tc.cut == 0 {
				if !bytes.Equal(out, f.as.out) {
					t.Error("something was changed")
				}
				return
			}
			// Packet by packet: before the silence nothing is moved, behind it everything by the
			// same time, sound, picture and clock.
			at := bytes.Index(f.sent, out[:10*tsPacket])
			if at < 0 {
				t.Fatal("the beginning was changed")
			}
			moved := int64(0)
			last := map[int]int64{}
			for i, in := 0, f.sent[at:]; i+tsPacket <= min(len(out), len(in)); i += tsPacket {
				was, is := in[i:i+tsPacket], out[i:i+tsPacket]
				if pid(was) != pid(is) {
					t.Fatalf("packet %d is of another stream", i/tsPacket)
				}
				check := func(kind int, was, is int64) {
					d := (was - is + tsWrap) % tsWrap
					if d != 0 && moved == 0 {
						moved = d
					}
					if d != moved {
						t.Fatalf("packet %d: PID %d is moved by %d, the others by %d", i/tsPacket, pid(in[i:]), d, moved)
					}
					if before, ok := last[kind]; ok && (is-before+tsWrap)%tsWrap > tsWrap/2 {
						t.Fatalf("packet %d: PID %d goes back", i/tsPacket, pid(in[i:]))
					}
					last[kind] = is
				}
				if p := pcrAt(was); p >= 0 {
					check(-1, readPCR(was[p:]), readPCR(is[p:]))
				}
				if _, dts := pesTimes(was, payloadAt(was)); was[1]&0x40 != 0 && dts >= 0 {
					check(pid(was), readTS(was[dts:]), readTS(is[dts:]))
				}
			}
			if got := time.Duration(moved) * time.Second / tsClockHz; (got - tc.cut).Abs() > 50*time.Millisecond {
				t.Errorf("moved by %v, want %v", got, tc.cut)
			}
		})
	}
}

// The viewer of a copy waits for a provider's silence once. The piece over it is no longer
// than the others.
func TestAViewerWaitsForASilenceOnce(t *testing.T) {
	up := silentProvider(t, func(second int) bool { return second >= 12 && second < 19 }, "-c:v", "libx264", "-preset", "ultrafast", "-g", "50", "-b:v", "800k")
	s := testService(t, Options{HTTPClient: up.Client(), Transcoder: oneEncoder(t)})
	u := &core.User{ID: 1, IsOwner: true}
	for _, container := range []string{"mpegts", "fmp4"} {
		t.Run(container, func(t *testing.T) {
			t.Parallel()
			c, err := s.SaveChannel(t.Context(), Channel{Name: container, Number: "1", Kind: "iptv", Enabled: true, StreamURL: up.URL + "/" + container + ".ts"})
			if err != nil {
				t.Fatal(err)
			}
			info, err := s.Tune(t.Context(), u, c.ID, core.ClientCaps{ClientID: container, Protocol: "vela", VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, HLSContainers: []string{container}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop(context.Background(), info.ID, u)
			ss, err := s.getSession(t.Context(), info.ID, u)
			if err != nil {
				t.Fatal(err)
			}
			ss.mu.Lock()
			relay := ss.owned.relay
			ss.mu.Unlock()
			pieces := map[int64]time.Duration{}
			var shown, longest time.Duration
			for began := time.Now(); time.Since(began) < 26*time.Second; time.Sleep(50 * time.Millisecond) {
				s.touchMedia(ss) // the app goes on reading
				relay.tl.mu.Lock()
				for _, seg := range relay.tl.window {
					if _, ok := pieces[seg.seq]; !ok && !seg.slate {
						pieces[seg.seq] = seg.dur
						shown, longest = shown+seg.dur, max(longest, seg.dur)
					}
				}
				relay.tl.mu.Unlock()
			}
			t.Logf("%d pieces with %.1f s, the longest %.1f s", len(pieces), shown.Seconds(), longest.Seconds())
			if longest > 5*time.Second || shown < 15*time.Second {
				t.Error("the viewer waits for the silence a second time")
			}
		})
	}
}

// silentProvider sends a channel as it is recorded and, on each connection, nothing in the
// seconds that quiet names. What it left out it never sends.
func silentProvider(t *testing.T, quiet func(second int) bool, args ...string) *httptest.Server {
	t.Helper()
	return burstProvider(t, 0, quiet, args...)
}

// burstProvider is one that sends so many seconds at once.
func burstProvider(t *testing.T, burst int, quiet func(second int) bool, args ...string) *httptest.Server {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	const seconds, slices = 100, 5
	whole, err := exec.CommandContext(t.Context(), ffmpeg, append(append([]string{"-hide_banner", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "100"}, args...),
		"-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "96k", "-ac", "2", "-muxrate", "1500k", "-f", "mpegts", "pipe:1")...).Output()
	if err != nil {
		t.Skipf("this ffmpeg can't make the stream: %v", err)
	}
	piece := func(i int) []byte {
		packets := len(whole) / tsPacket
		return whole[i*packets/(seconds*slices)*tsPacket : (i+1)*packets/(seconds*slices)*tsPacket]
	}
	// One clock for all connections: whoever connects again in a silence gets nothing either.
	var mu sync.Mutex
	var began time.Time
	open := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if began.IsZero() || open == 0 && time.Since(began) > 50*time.Second {
			began = time.Now().Add(-2 * time.Second)
		}
		open++
		from := began
		mu.Unlock()
		defer func() { mu.Lock(); open--; mu.Unlock() }()
		now := func() int {
			at := int(time.Since(from) * slices / time.Second)
			if burst > 0 {
				at -= at % (burst * slices)
			}
			return at
		}
		w.Header().Set("Content-Type", "video/mp2t")
		w.(http.Flusher).Flush()
		tick := time.NewTicker(time.Second / slices)
		defer tick.Stop()
		for i := max(0, now()-2*slices); i < seconds*slices; i++ {
			for i > now() {
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
			if quiet(i/slices) || quiet(now()/slices) {
				continue
			}
			_, _ = w.Write(piece(i))
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() { up.CloseClientConnections(); up.Close() })
	return up
}

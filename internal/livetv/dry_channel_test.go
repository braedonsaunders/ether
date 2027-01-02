package livetv

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// dryStream sends what frame returns, one after the other, 40 ms apart.
type dryStream struct {
	frame func(i int) []byte
	i     int
	rest  []byte
}

func (d *dryStream) Read(b []byte) (int, error) {
	for len(d.rest) == 0 {
		time.Sleep(40 * time.Millisecond)
		if d.rest = d.frame(d.i); d.rest == nil {
			return 0, io.EOF
		}
		d.i++
	}
	n := copy(b, d.rest)
	d.rest = d.rest[n:]
	return n, nil
}

func (g *tsGen) sound(size int) (out []byte) {
	out = g.pkt(0x101, true, nil, append(pesHeader(0xc0, g.dts, g.dts), 0xff, 0xf1))
	for range size {
		out = append(out, g.pkt(0x101, false, nil, make([]byte, 184))...)
	}
	g.dts += 3600
	return out
}

func (g *tsGen) stuffing() (out []byte) {
	for range 40 {
		out = append(out, g.pkt(0x1fff, false, nil, make([]byte, 184))...)
	}
	return out
}

// unnamed moves sound and picture to packets the program doesn't name.
func unnamed(b []byte) []byte {
	for p := b; len(p) > 0; p = p[tsPacket:] {
		if id := pid(p); id == 0x100 || id == 0x101 {
			p[1], p[2] = p[1]&0xe0|0x02, byte(id)
		}
	}
	return b
}

func without(b []byte, id int) (out []byte) {
	for ; len(b) > 0; b = b[tsPacket:] {
		if pid(b) != id {
			out = append(out, b[:tsPacket]...)
		}
	}
	return out
}

// The provider's bytes go on, but not as usual. What is sound or picture reaches
// the reader within a second, whatever is missing beside it; and only where
// neither comes has the provider stalled.
func TestAChannelWithoutPicturesKeepsItsSound(t *testing.T) {
	noise := make([]byte, 40*tsPacket)
	for _, tc := range []struct {
		name    string
		after   func(g *tsGen, i int) []byte // after four seconds as usual
		gap     time.Duration                // the longest wait, a second if not said
		dry     bool                         // nothing more to store
		stalled bool
	}{
		{name: "as usual", after: func(g *tsGen, _ int) []byte { return g.next() }},
		{name: "the picture stops on a thin channel", after: func(g *tsGen, _ int) []byte { return g.sound(1) }},
		{name: "the picture stops on a thick channel", after: func(g *tsGen, _ int) []byte { return append(g.sound(200), g.stuffing()...) }},
		{name: "a picture every ten seconds", after: func(g *tsGen, i int) []byte {
			if i%250 == 0 {
				return g.next()
			}
			return g.sound(1)
		}},
		{name: "the program names a picture that never comes", after: func(g *tsGen, i int) []byte {
			old := g.next()
			g.videoPID = 0x120
			psi := g.psi()
			g.videoPID = 0
			return append(psi, without(without(old, 0), 0x1000)...)
		}},
		{name: "one picture spread over ten seconds", gap: 2 * time.Second, after: func(g *tsGen, i int) []byte {
			if i%250 == 0 {
				return g.next()
			}
			return append(g.sound(1), g.pkt(g.video(), false, nil, make([]byte, 184))...)
		}},
		{name: "the program that is named first is empty", after: func(g *tsGen, i int) []byte {
			psi := g.psi() // names 0x100 and 0x101
			old := g.next()
			return append(psi, unnamed(without(without(old, 0), 0x1000))...)
		}},
		{name: "the program changes its version", after: func(g *tsGen, i int) []byte {
			b := g.next()
			for p := b; len(p) > 0; p = p[tsPacket:] {
				if pid(p) == 0x1000 {
					p[payloadAt(p)+6] = 0xc1 | byte(i/260%32)<<1
				}
			}
			return b
		}},
		{name: "the picture moves to another place each time", after: func(g *tsGen, i int) []byte {
			g.videoPID = 0x110 + i/260
			return g.next()
		}},
		{name: "two programs take turns", after: func(g *tsGen, i int) []byte {
			g.videoPID, g.ac3 = 0x100+i/260%2*0x20, i/260%2 == 1
			return g.next()
		}},
		{name: "only stuffing", after: func(g *tsGen, _ int) []byte { return g.stuffing() }, stalled: true},
		{name: "no packets to be found", after: func(*tsGen, int) []byte { return noise }, dry: true, stalled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
				tap := &upstreamTap{ctx: ctx, cancel: cancel, ts: newTSSplicer(), lastData: time.Now()}
				tap.cond = sync.NewCond(&tap.mu)
				tap.allocRingLocked(tapRing)
				const usual, all = 100, 850 // frames: 4 s and 30 s more
				done := make(chan error, 1)
				go func() {
					done <- tap.fillTS(&dryStream{frame: func(i int) []byte {
						switch {
						case i < usual:
							return g.next()
						case i < all:
							return tc.after(g, i-usual)
						}
						return nil
					}})
				}()
				time.Sleep(usual * 40 * time.Millisecond)
				synctest.Wait()
				var waits, longest time.Duration
				written, stalled := int64(0), false
				for range (all - usual) * 40 / 200 {
					time.Sleep(200 * time.Millisecond)
					synctest.Wait()
					tap.mu.Lock()
					if waits += 200 * time.Millisecond; tap.written != written {
						written, waits = tap.written, 0
					}
					longest = max(longest, waits)
					d := tap.stallDecisionLocked(time.Now())
					stalled = stalled || d.silence >= d.threshold
					tap.mu.Unlock()
				}
				if dry := longest > max(tc.gap, time.Second); dry != tc.dry {
					t.Errorf("the reader waited %v for something new", longest)
				}
				if stalled != tc.stalled {
					t.Errorf("stalled: %v, want %v", stalled, tc.stalled)
				}
				if err := <-done; err != io.EOF {
					t.Fatal(err)
				}
			})
		})
	}
}

// A picture that a dying connection cuts short never reaches the reader, not
// even if the provider pauses in the middle of it.
func TestAPauseInsideAPictureLeavesItWhole(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
	s := newTSSplicer()
	feed := func(b []byte, after time.Duration) []byte {
		now = now.Add(after)
		s.arrive(now)
		out, _ := s.feed(b, nil, 0)
		return out
	}
	for range 25 {
		feed(g.next(), 40*time.Millisecond)
	}
	frame := without(g.next(), 0x101)
	frame = frame[len(frame)-2*tsPacket:] // the picture's two packets
	if out := scanOut(t, feed(frame[:tsPacket], 40*time.Millisecond)); len(out) == 0 || out[len(out)-1].pusi && out[len(out)-1].pid == 0x100 {
		t.Fatalf("the picture before is not there, or the new one is there too early: %+v", out)
	}
	if out := feed(frame[tsPacket:], 8*time.Second); len(out) != 0 {
		t.Fatalf("%d packets of a picture that isn't known to be whole", len(out)/tsPacket)
	}
	s.reconnect(false)
	if len(s.held) != 0 {
		t.Fatal("the torn picture is kept for the next connection")
	}
}

// clockedFeed gives a splicer the provider's bytes at their times.
type clockedFeed struct {
	s   *tsSplicer
	now time.Time
	out []byte
}

func (c *clockedFeed) feed(b []byte, after time.Duration) []byte {
	c.now = c.now.Add(after)
	c.s.arrive(c.now)
	at := len(c.out)
	c.out, _ = c.s.feed(b, c.out, int64(at))
	return c.out[at:]
}

func newClockedFeed() *clockedFeed {
	return &clockedFeed{s: newTSSplicer(), now: time.Unix(1_800_000_000, 0)}
}

// bigPicture is one picture in pieces of 20 ms, with sound beside it.
func (g *tsGen) bigPicture(key bool, took time.Duration, packets int) (pieces [][]byte) {
	var adapt []byte
	if key {
		adapt = []byte{0x40}
	}
	dts, n := g.dts, int(took/(20*time.Millisecond))
	first := append(g.psi(), g.pkt(0x100, true, adapt, append(pesHeader(0xe0, dts, dts), make([]byte, 100)...))...)
	for i := range n {
		piece := first
		first = nil
		if i%2 == 0 {
			piece = append(piece, g.sound(1)...)
		}
		for j := range packets / n {
			body := make([]byte, 184)
			body[0], body[1], body[2] = byte(i), byte(j>>8), byte(j)
			piece = append(piece, g.pkt(0x100, false, nil, body)...)
		}
		pieces = append(pieces, piece)
	}
	return pieces
}

// pictures returns the bytes of each picture.
func pictures(b []byte, id int) (out [][]byte) {
	for ; len(b) > 0; b = b[tsPacket:] {
		if pid(b) != id {
			continue
		}
		if b[1]&0x40 != 0 {
			out = append(out, nil)
		}
		if len(out) > 0 {
			out[len(out)-1] = append(out[len(out)-1], b[payloadAt(b):tsPacket]...)
		}
	}
	return out
}

// A big picture takes its time on the line, and the line dies before its end.
// The next connection sends it again: it is in the store whole and once. If
// it took so long that a part went on, the stream goes on at a keyframe, and
// never with the second half missing.
func TestABigPictureCutShort(t *testing.T) {
	const packets = 11000 // 2 MB
	for _, tc := range []struct {
		took, died time.Duration
		torn       bool
	}{
		{900 * time.Millisecond, 300 * time.Millisecond, false},
		{900 * time.Millisecond, 700 * time.Millisecond, false},
		{1500 * time.Millisecond, 1200 * time.Millisecond, false},
		{2500 * time.Millisecond, 2 * time.Second, true},
	} {
		t.Run(tc.died.String(), func(t *testing.T) {
			for _, dedupe := range []bool{false, true} {
				g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
				c := newClockedFeed()
				for range 26 {
					c.feed(g.next(), 40*time.Millisecond)
				}
				before := g.dts - 3600
				big := g.bigPicture(false, tc.took, packets)
				for _, piece := range big[:tc.died/(20*time.Millisecond)] {
					c.feed(piece, 20*time.Millisecond)
				}
				last := pictures(c.out, 0x100)
				if torn := len(last[len(last)-1]) > 1000; torn != tc.torn {
					t.Fatalf("a part of the picture is in the store: %v, want %v", torn, tc.torn)
				}
				c.s.reconnect(dedupe)
				was := len(c.out)
				again := &tsGen{cc: map[int]byte{}, dts: before - 25*3600, gop: 25}
				for range 26 { // what it has kept comes in a burst
					c.feed(again.next(), time.Millisecond)
				}
				for _, piece := range again.bigPicture(false, tc.took, packets) {
					c.feed(piece, time.Millisecond)
				}
				resent := 0
				for range 30 {
					c.feed(again.next(), 40*time.Millisecond)
				}
				var want []byte
				for _, piece := range big {
					want = append(want, piece...)
				}
				whole := pictures(want, 0x100)[0]
				for _, p := range pictures(c.out[was:], 0x100) {
					if len(p) > 1000 {
						resent++
						if !tc.torn && !bytes.Equal(p[19:], whole[19:]) {
							t.Fatalf("dedupe %v: %d bytes of the picture, want %d", dedupe, len(p), len(whole))
						}
					}
				}
				if !tc.torn && resent != 1 {
					t.Errorf("dedupe %v: the picture is there %d times", dedupe, resent)
				}
				for i, p := range scanOut(t, c.out[was:]) {
					if p.pid == 0x100 && p.pusi {
						if tc.torn && !p.key {
							t.Errorf("dedupe %v: packet %d goes on without a keyframe", dedupe, i)
						}
						break
					}
				}
				checkOrder(t, c.out)
			}
		})
	}
}

// checkOrder finds every step back in time and every break in the counters.
func checkOrder(t *testing.T, b []byte) {
	t.Helper()
	dts, cc := map[int]int64{}, map[int]byte{}
	for i, p := range scanOut(t, b) {
		if p.hasTS {
			if last, ok := dts[p.pid]; ok && p.dts <= last {
				t.Fatalf("packet %d on %#x goes back from %d to %d", i, p.pid, last, p.dts)
			}
			dts[p.pid] = p.dts
		}
		if last, ok := cc[p.pid]; ok && p.payload && p.cc != (last+1)&0x0f {
			t.Fatalf("packet %d on %#x: counter %d after %d", i, p.pid, p.cc, last)
		}
		cc[p.pid] = p.cc
	}
}

// A new connection that brings sound and no picture gives its sound at once, and
// the picture joins when it comes, at a keyframe. One that brings pictures is
// entered at their first keyframe, however long that takes.
func TestAReconnectWithoutPictures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dryFirst time.Duration // the old connection's last seconds: sound alone
		clock    int64         // the new connection's own clock
		unnamed  bool          // the program names neither, before and after
		pictures bool          // the new one brings some, but no keyframe for eight seconds
	}{
		{name: "sound alone for ten seconds"},
		{name: "sound alone, before and after", dryFirst: 12 * time.Second},
		{name: "sound alone, on another clock", dryFirst: 12 * time.Second, clock: 1 << 32},
		{name: "sound the program doesn't name", unnamed: true},
		{name: "pictures, the keyframe late", pictures: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
			c := newClockedFeed()
			sent := func(b []byte) []byte {
				if tc.unnamed {
					return unnamed(b)
				}
				return b
			}
			for range 60 {
				c.feed(sent(g.next()), 40*time.Millisecond)
			}
			for range tc.dryFirst / (40 * time.Millisecond) {
				c.feed(g.sound(1), 40*time.Millisecond)
			}
			c.s.reconnect(false)
			was := len(c.out)
			n := &tsGen{cc: map[int]byte{}, dts: g.dts + 90000 + tc.clock, gop: 1 << 30, frame: 1}
			quiet, longest := time.Duration(0), time.Duration(0)
			for i := range 250 {
				var b []byte
				if i%10 == 0 {
					b = n.psi()
				}
				if tc.pictures {
					b = append(b, n.next()...)
				} else {
					b = append(b, n.sound(1)...)
				}
				quiet += 40 * time.Millisecond
				got := c.feed(sent(b), 40*time.Millisecond)
				if len(without(got, 0x101)) < len(got) || len(without(got, 0x201)) < len(got) {
					quiet = 0
				}
				longest = max(longest, quiet)
				if tc.pictures && i == 199 {
					if len(c.out) != was {
						t.Fatal("entered before the keyframe")
					}
					n.gop, n.frame = 25, 0
				}
			}
			if !tc.pictures && longest > 1200*time.Millisecond {
				t.Errorf("the reader waited %v for the sound", longest)
			}
			if tc.unnamed {
				checkOrder(t, c.out)
				return
			}
			// The picture is back, in the middle of a group.
			n.gop, n.frame = 25, 10
			for range 60 {
				c.feed(n.next(), 40*time.Millisecond)
			}
			first := true
			shown := 0
			for _, p := range scanOut(t, c.out[was:]) {
				if p.pid == 0x100 && p.pusi {
					if first && !p.key {
						t.Error("the picture joins without a keyframe")
					}
					first = false
					shown++
				}
			}
			if shown < 40 {
				t.Errorf("%d pictures after the keyframe", shown)
			}
			checkOrder(t, c.out)
		})
	}
}

// Where a new connection goes on is decided by the picture, and by the sound that
// ran beside it once the picture has stopped. A stream that ended long ago
// doesn't move the timeline (past half a wrap, 13 hours, its time looks like the
// future), nor does one with a clock of its own, and each is heard afterwards.
func TestAReconnectGoesOnWithTheChannelsOwnTime(t *testing.T) {
	const hour = 3600 * int64(tsClockHz)
	ttml := []byte{0x06, 0xe1, 0x02, 0xf0, 3, 0x7f, 1, 0x20}
	sound, private, subtitle := []byte{0x0f, 0xe1, 0x02, 0xf0, 0}, []byte{0x06, 0xe1, 0x02, 0xf0, 0}, []byte{0x06, 0xe1, 0x02, 0xf0, 2, 0x59, 0}
	for _, tc := range []struct {
		name   string
		stream []byte // the program's third stream
		at     int64  // its times beside the channel's
		ended  bool   // it is sent at the beginning only
		jump   int64  // of the sound's own times after the picture has stopped
		beside bool   // it comes with the picture's own times and stops with it
	}{
		{name: "a sound that ended an hour ago", stream: sound, at: -hour, ended: true},
		{name: "a sound that ended 14 hours ago", stream: sound, at: -14 * hour, ended: true},
		{name: "a sound that ended 26 hours ago", stream: sound, at: -26 * hour, ended: true},
		{name: "a picture that ended 14 hours ago", stream: sound, ended: true, jump: 14 * hour},
		{name: "subtitles five seconds ahead", stream: subtitle, at: 5 * tsClockHz},
		{name: "private data that stops with the picture", stream: private, beside: true},
		{name: "text that stops with the picture", stream: ttml, beside: true},
		{name: "private data five seconds ahead", stream: private, at: 5 * tsClockHz},
		{name: "private data an hour ahead", stream: private, at: hour},
		{name: "a second sound five seconds ahead", stream: sound, at: 5 * tsClockHz},
		{name: "a second sound an hour ahead", stream: sound, at: hour},
		{name: "a second sound an hour behind", stream: sound, at: -hour},
		{name: "a second sound six hours ahead", stream: sound, at: 6 * hour},
	} {
		for variant := range 8 {
			stopped, soundOnly, first := variant&1 != 0, variant&2 != 0, variant&4 != 0
			if (tc.jump != 0 || tc.beside) && !stopped {
				continue
			}
			name := tc.name
			if stopped {
				name += ", the picture had stopped"
			}
			if soundOnly {
				name += ", sound alone afterwards"
			}
			if first {
				name += ", sent first"
			}
			t.Run(name, func(t *testing.T) {
				c := newClockedFeed()
				offset := tc.at
				send := func(g *tsGen, i int, picture, third bool) {
					var b []byte
					at := ((g.dts+offset)%tsWrap + tsWrap) % tsWrap
					if picture {
						b = without(without(g.next(), 0), 0x1000)
					} else {
						b = g.sound(1)
					}
					if third {
						other := g.pkt(0x102, true, nil, append(pesHeader(0xbd, at, at), 1, 2, 3))
						if first {
							b = append(other, b...)
						} else {
							b = append(b, other...)
						}
					}
					if i%25 == 0 {
						pmt := psiSection(2, append([]byte{0, 1, 0xc1, 0, 0, 0xe1, 0, 0xf0, 0, 0x1b, 0xe1, 0, 0xf0, 0, 0x0f, 0xe1, 1, 0xf0, 0}, tc.stream...))
						b = append(append(without(g.psi(), 0x1000), g.pkt(0x1000, true, nil, pmt)...), b...)
					}
					c.feed(b, 40*time.Millisecond)
				}
				g := &tsGen{cc: map[int]byte{}, dts: 2 * hour, gop: 25}
				if tc.beside {
					g.audioLead = 9000
				}
				for i := range 350 {
					send(g, i, true, !tc.ended || i < 25)
				}
				if stopped {
					alone := 300
					if tc.beside {
						alone, g.dts = 75, g.dts+g.audioLead
					}
					g.dts += tc.jump
					for i := range alone {
						send(g, i, false, !tc.ended && !tc.beside)
					}
				}
				last := map[int]int64{}
				for _, p := range scanOut(t, c.out) {
					if p.hasTS {
						last[p.pid] = p.dts
					}
				}
				c.s.reconnect(false)
				was := len(c.out)
				n := &tsGen{cc: map[int]byte{}, dts: 7 * hour, gop: 25}
				if tc.ended {
					offset = 0 // it is back, and beside the others
				}
				for i := range 150 {
					send(n, i, !soundOnly, true)
				}
				heard := map[int]int{}
				for _, p := range scanOut(t, c.out[was:]) {
					if !p.hasTS {
						continue
					}
					if heard[p.pid]++; heard[p.pid] > 1 {
						continue
					}
					gap := (p.dts - last[p.pid] + tsWrap) % tsWrap
					if p.pid == 0x101 && (gap == 0 || gap > 5*3600) || p.pid == 0x100 && !stopped && gap != 3600 {
						t.Errorf("%#x goes on %.2f s after the last it had", p.pid, float64((gap+tsWrap/2)%tsWrap-tsWrap/2)/tsClockHz)
					}
				}
				if heard[0x101] < 100 || heard[0x102] < 100 || !soundOnly && heard[0x100] < 140 {
					t.Errorf("packets with a time after the reconnect: %v", heard)
				}
			})
		}
	}
}

// The decoder is told how many pictures its input was given: a picture that
// stays away while none goes in says nothing about the graphics card.
func TestTheTapCountsThePicturesItHandsOut(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g := &tsGen{cc: map[int]byte{}, dts: 90000, gop: 25}
	tap := &upstreamTap{ctx: ctx, cancel: cancel, ts: newTSSplicer(), lastData: time.Now()}
	tap.cond = sync.NewCond(&tap.mu)
	tap.allocRingLocked(500*tsPacket + 77) // a packet lies across its end
	grant := &inputGrant{}                 // counted whatever the input is for
	rd := &tapReader{g: grant, paired: &pairedReader{}}
	beside := &tapReader{g: grant, paired: &pairedReader{}} // another decoder on the same grant
	off, buf := int64(0), make([]byte, 1000)
	read := func(want int64, b []byte) {
		t.Helper()
		if err := tap.fillTS(bytes.NewReader(b)); err != io.EOF {
			t.Fatal(err)
		}
		for off < tap.written {
			n, next, err := tap.readAs(ctx, rd, off, buf)
			if err != nil {
				t.Fatal(err)
			}
			off = next
			_ = n
		}
		if got := rd.paired.pictures.Load(); got != want {
			t.Fatalf("%d pictures were handed out, counted %d", want, got)
		}
		if got, full := rd.paired.fullOnes.Load(), want/25+min(want%25, 1); got != full {
			t.Fatalf("%d full pictures were handed out, counted %d", full, got)
		}
	}
	for i := range 8 {
		var b []byte
		for range 25 {
			b = append(b, g.next()...)
		}
		// The last one waits until the next begins.
		read(int64(25*(i+1)-1), b)
	}
	// Sound alone: half a second later the last picture goes on, and no more.
	var b []byte
	for range 25 {
		b = append(b, g.sound(1)...)
	}
	time.Sleep(time.Millisecond)
	read(199, b)
	if n := beside.paired.pictures.Load(); n != 0 {
		t.Fatalf("%d pictures count for a decoder that was given none", n)
	}
	if got := tap.written; got < 501*tsPacket {
		t.Fatalf("the ring never went round: %d bytes", got)
	}
}

// Two decoders on one input, as while one is replaced: a new clock stops the one that
// comes to it, and says nothing to the one that began behind it.
func TestEachDecoderHasItsOwnCount(t *testing.T) {
	g := &tsGen{cc: map[int]byte{}, dts: 100 * 90000, gop: 25}
	var film []byte
	for range 50 {
		film = append(film, g.next()...)
	}
	for range 50 {
		film = append(film, g.sound(1)...)
	}
	g.dts -= 50 * 90000
	for range 50 {
		film = append(film, g.next()...)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		w.Write(film)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	s := testService(t, Options{HTTPClient: up.Client()})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ss := &session{ctx: ctx, cancel: cancel, info: SessionInfo{ID: "steady-m", Channel: Channel{ID: "m", Kind: "iptv"}}}
	if err := s.grantInput(ss, StreamSource{ID: "a", URL: up.URL + "/live/1.ts"}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	defer s.revokeInput(ss)
	open := func(input string) func() (transcode.PictureCount, bool) {
		input, count := s.pairedInput(ss, input)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, input, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		go func() { defer resp.Body.Close(); io.Copy(io.Discard, resp.Body) }()
		return count
	}
	input, err := s.relayInput(ss)
	if err != nil {
		t.Fatal(err)
	}
	until := func(count func() (transcode.PictureCount, bool), ok func(transcode.PictureCount) bool) transcode.PictureCount {
		t.Helper()
		n, _ := count()
		for end := time.Now().Add(time.Minute); !ok(n); n, _ = count() {
			if time.Now().After(end) {
				t.Fatalf("counted %+v", n)
			}
			time.Sleep(10 * time.Millisecond)
		}
		return n
	}
	first := open(input)
	was := until(first, func(n transcode.PictureCount) bool { return n.Anew != 0 })
	if was.All != 50 || was.Full != 2 {
		t.Fatalf("before the new clock there were 50 pictures, counted %+v", was)
	}
	second := open(input + "?" + relayJoinQuery + "=back&at=" + strconv.FormatInt(was.Anew, 10))
	if n := until(second, func(n transcode.PictureCount) bool { return n.All >= 45 }); n.Anew != 0 || n.Full != 2 {
		t.Fatalf("the second was given all from the first full picture on, counted %+v", n)
	}
	if n, _ := first(); n != was {
		t.Fatalf("the second's pictures count for the first: %+v", n)
	}
	// Later decoders don't take the name of one that still runs.
	for range 20 {
		s.pairedInput(ss, input)
	}
	if g := s.sessionGrant(ss); g.pairedReader("1") == nil || g.pairedReader("2") == nil || len(g.paired) > 10 {
		t.Fatalf("%d names are kept, those that still run: %v, %v", len(g.paired), g.pairedReader("1") != nil, g.pairedReader("2") != nil)
	}
	// A picture that was only late stopped nobody: the next decoder begins at the live
	// edge, not at the place of an earlier one.
	late := open(input + "?" + relayJoinQuery + "=back&at=0")
	until(late, func(n transcode.PictureCount) bool { return n.All >= 20 })
	time.Sleep(100 * time.Millisecond)
	if n, _ := late(); n.All > 25 || n.Full != 1 || n.Anew != 0 {
		t.Fatalf("it was given more than the last group of pictures: %+v", n)
	}
}

// Where the picture's time begins anew after it was away, a decoder's input stops, and
// the next one begins with the first full picture behind it. A gap that ffmpeg fills, a
// new clock without a gap and a reader that only copies go on.
func TestADecoderStopsWhereThePictureBeginsAnew(t *testing.T) {
	for _, tc := range []struct {
		name  string
		away  int   // sound alone, frames
		step  int64 // of both clocks after it
		lost  bool  // the pictures of that time are lost, not late
		copy  bool
		noKey bool // the channel sends no full picture any more
		stops bool
	}{
		{name: "nothing happens"},
		{name: "three seconds are lost", away: 75, lost: true},
		{name: "three seconds come late", away: 75},
		{name: "ten seconds are lost", away: 250, lost: true, stops: true},
		{name: "the clock begins anew", step: -50 * 90000},
		{name: "the clock begins anew after a gap", away: 50, lost: true, step: -50 * 90000, stops: true},
		{name: "the same, and no full picture ever comes", away: 50, lost: true, step: -50 * 90000, noKey: true, stops: true},
		{name: "the same, copied", away: 50, lost: true, step: -50 * 90000, copy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			g := &tsGen{cc: map[int]byte{}, dts: 100 * 90000, gop: 25}
			tap := &upstreamTap{ctx: ctx, cancel: cancel, ts: newTSSplicer(), lastData: time.Now()}
			tap.cond = sync.NewCond(&tap.mu)
			tap.allocRingLocked(4000 * tsPacket)
			paired := &pairedReader{}
			fill := func(b []byte) {
				if err := tap.fillTS(bytes.NewReader(b)); err != io.EOF {
					t.Fatal(err)
				}
			}
			var before, after []byte
			for range 40 {
				before = append(before, g.next()...)
			}
			at := g.dts
			for range tc.away {
				before = append(before, g.sound(1)...)
			}
			if !tc.lost {
				g.dts = at
			}
			g.dts += tc.step
			for range 5 { // no full one among them
				after = append(after, g.next()...)
			}
			fill(before)
			step := tap.written
			fill(after)
			var got atomic.Int64
			done := make(chan struct{})
			rd := &tapReader{g: &inputGrant{}, paired: paired}
			if tc.copy {
				rd.paired = nil
			}
			go func() {
				defer close(done)
				off, buf := int64(0), make([]byte, 1000)
				for {
					n, next, err := tap.readAs(ctx, rd, off, buf)
					if err != nil {
						return
					}
					off = next
					got.Add(int64(n))
				}
			}()
			defer func() { cancel(); <-done }()
			settle := func() {
				for last := int64(-1); last != got.Load() || last == 0; {
					last = got.Load()
					time.Sleep(20 * time.Millisecond)
				}
			}
			settle()
			if paired.stopped.Load() != 0 {
				t.Fatal("told before a full picture was there")
			}
			after = nil
			if tc.noKey {
				g.gop = 1 << 30
				for range 200 { // eight seconds more
					after = append(after, g.next()...)
				}
				fill(after)
				settle()
				if paired.stopped.Load() != 0 {
					t.Fatal("told while a full picture may still come")
				}
				after = nil
			}
			for range 150 {
				after = append(after, g.next()...)
			}
			fill(after)
			for range 250 {
				if !tc.stops || paired.stopped.Load() != 0 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			settle()
			if tc.stops != (paired.stopped.Load() != 0) || tc.stops != (got.Load() < tap.written) || got.Load() < step-10*tsPacket {
				t.Fatalf("stopped at %d after %d of %d bytes, the step is near %d", paired.stopped.Load(), got.Load(), tap.written, step)
			}
			if !tc.stops {
				return
			}
			tap.mu.Lock()
			defer tap.mu.Unlock()
			place := paired.stopped.Load()
			off, _ := tap.anewEntryLocked(place)
			if off < got.Load()-5*tsPacket || !tc.noKey && tap.fullPicturesLocked(off, off+5*tsPacket) != 1 {
				t.Fatalf("the next decoder begins at %d, the last ended at %d", off, got.Load())
			}
			if _, again := tap.anewLocked(off, off); again {
				t.Fatal("and would stop at the same place")
			}
			// Once the place is no longer buffered, it begins at the live edge.
			tap.written += int64(len(tap.ring))
			if off, ok := tap.anewEntryLocked(place); !ok || off < tap.ringStartLocked() {
				t.Fatalf("a place that is gone: %d, %v", off, ok)
			}
		})
	}
}

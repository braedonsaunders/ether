package livetv

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

// showing is a connection that sends the programme's pictures from one on, on a
// clock of its own. Every picture carries its number unless it is a still image.
func showing(from, to int, clock int64, still bool) []byte {
	g := &tsGen{cc: map[int]byte{}, dts: clock, frame: from, gop: 12, audioLead: -1800}
	var out []byte
	for n := from; n < to; n++ {
		frame := g.next()
		for i := 0; i < len(frame) && !still; i += tsPacket {
			if p := frame[i : i+tsPacket]; pid(p) == g.video() && p[1]&0x40 == 0 {
				binary.BigEndian.PutUint64(p[payloadAt(p):], uint64(n)+1)
			}
		}
		out = append(out, frame...)
	}
	return out
}

// shownPictures reads the numbers of the pictures in out, and checks that picture and
// sound go on without a step back or a hole.
func shownPictures(t *testing.T, out []byte) []int {
	t.Helper()
	var shown []int
	last := map[int]int64{}
	for i, s := range scanOut(t, out) {
		p := out[i*tsPacket : (i+1)*tsPacket]
		if s.pid == 0x100 && !s.pusi && s.payload {
			shown = append(shown, int(binary.BigEndian.Uint64(p[payloadAt(p):]))-1)
		}
		if !s.hasTS {
			continue
		}
		if before, ok := last[s.pid]; ok && (s.dts <= before || s.pid == 0x100 && s.dts != before+3600) {
			t.Fatalf("stream %#x goes from %d to %d after picture %v", s.pid, before, s.dts, shown[max(0, len(shown)-3):])
		}
		last[s.pid] = s.dts
	}
	return shown
}

// A provider begins each connection with what it sent of late, on a clock that starts
// anew. Nobody sees those pictures a second time, and none is missing.
func TestTSSpliceKnowsResentPicturesOnAnotherClock(t *testing.T) {
	for name, tc := range map[string]struct {
		from   int
		dedupe bool
	}{
		"begins at a full picture":                   {from: 24, dedupe: true},
		"begins between full pictures":               {from: 29, dedupe: true},
		"begins with the whole programme":            {from: 0, dedupe: true},
		"readers have no reserve, all comes at once": {from: 24},
	} {
		t.Run(name, func(t *testing.T) {
			sp := newTSSplicer()
			now := time.Unix(1000, 0)
			sp.arrive(now)
			out, _ := sp.feed(showing(0, 100, 900000, false), nil, 0)
			for again := range 3 { // each connection is replaced in turn
				sp.reconnect(tc.dedupe)
				now = now.Add(10 * time.Second)
				sp.arrive(now)
				from := tc.from + 100*again
				out, _ = sp.feed(showing(from, 200+100*again, 5000*int64(again+1), false), out, int64(len(out)))
				if !sp.joinedOnce(t).continued {
					t.Fatal("the new connection doesn't go on from the last picture")
				}
			}
			shown := shownPictures(t, out)
			if len(shown) < 390 {
				t.Fatalf("%d pictures shown", len(shown))
			}
			for i, n := range shown {
				if n != i {
					t.Fatalf("picture %d comes where %d belongs", n, i)
				}
			}
		})
	}
}

func (s *tsSplicer) joinedOnce(t *testing.T) *tsJoin {
	t.Helper()
	j := s.joined
	if s.joined = nil; j == nil {
		t.Fatal("the new connection was not entered")
	}
	return j
}

// What a new connection brings that was not shown before is entered at its first full
// picture, as ever.
func TestTSSpliceEntersNewPicturesAtOnce(t *testing.T) {
	for _, from := range []int{240, 245} {
		sp := newTSSplicer()
		out, _ := sp.feed(showing(0, 100, 900000, false), nil, 0)
		sp.reconnect(true)
		out, _ = sp.feed(showing(from, 300, 5000, false), out, int64(len(out)))
		if j := sp.joinedOnce(t); j.continued || j.resent != 0 {
			t.Fatalf("new pictures taken for old ones: %+v", j)
		}
		shown := shownPictures(t, out)
		if want := (from + 11) / 12 * 12; shown[99] != want {
			t.Fatalf("after picture %d comes %d, want %d", shown[98], shown[99], want)
		}
	}
}

// A connection may begin further back than the one before it did.
func TestTSSpliceFindsTheKnownBehindOlderPictures(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(120, 200, 900000, false), nil, 0)
	sp.reconnect(true)
	stream := showing(0, 300, 5000, false)
	for len(stream) > 0 {
		now = now.Add(5 * time.Millisecond)
		sp.arrive(now)
		n := min(len(stream), 5*tsPacket*7+11)
		var more []byte
		more, _ = sp.feed(stream[:n], nil, int64(len(out)))
		out, stream = append(out, more...), stream[n:]
	}
	if !sp.joinedOnce(t).continued {
		t.Fatal("the new connection doesn't go on from the last picture")
	}
	for i, n := range shownPictures(t, out) {
		if n != 120+i {
			t.Fatalf("picture %d comes where %d belongs", n, 120+i)
		}
	}
}

// A still image looks the same for ever. It must not keep a new connection out.
func TestTSSpliceStillImageGoesOn(t *testing.T) {
	sp := newTSSplicer()
	out, _ := sp.feed(showing(0, 100, 900000, true), nil, 0)
	before := len(out)
	sp.reconnect(true)
	out, _ = sp.feed(showing(0, 60, 5000, true), out, int64(len(out)))
	if got := (len(out) - before) / tsPacket / 4; got < 58 {
		t.Fatalf("only %d of 60 pictures of a still image went on", got)
	}
	shownPictures(t, out)
}

// Readers without a reserve don't wait for old pictures that come no faster than they play.
func TestTSSpliceStarvedReadersDontWait(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(0, 300, 900000, false), nil, 0)
	before := len(out)
	sp.reconnect(false)
	stream, step := showing(0, 300, 5000, false), 4*tsPacket
	for i := 0; i < len(stream); i += step {
		now = now.Add(40 * time.Millisecond)
		sp.arrive(now)
		out, _ = sp.feed(stream[i:min(i+step, len(stream))], out, int64(len(out)))
		if len(out) > before {
			if played := now.Sub(time.Unix(1000, 0)); played > 3*time.Second {
				t.Fatalf("starved readers waited %v", played)
			}
			return
		}
	}
	t.Fatal("starved readers got nothing")
}

// What is sent again can be longer than any wait for a full picture allows, and a
// picture in it can differ from the one that was shown. Neither shows anything twice.
func TestTSSpliceKnowsALongBurstWithADamagedPicture(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	feed := func(stream, out []byte, damaged int) []byte {
		pictures := 0
		for i := 0; i < len(stream); i += tsPacket {
			if p := stream[i : i+tsPacket]; pid(p) == 0x100 && p[1]&0x40 == 0 {
				if pictures++; pictures == damaged {
					p[tsPacket-1] ^= 0xff
				}
			}
		}
		for i := 0; i < len(stream); i += 4 * tsPacket {
			now = now.Add(time.Millisecond)
			sp.arrive(now)
			more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
			out = append(out, more...)
			if sp.seekBytes > 64*tsPacket {
				t.Fatalf("%d bytes sent again count towards giving up", sp.seekBytes)
			}
		}
		return out
	}
	out := feed(showing(0, 900, 900000, false), nil, 300)
	sp.reconnect(true)
	out = feed(showing(100, 1000, 5000, false), out, 0)
	if j := sp.joinedOnce(t); !j.continued || j.resent < 700 {
		t.Fatalf("joined as %+v", j)
	}
	for i, n := range shownPictures(t, out) {
		if n != i {
			t.Fatalf("picture %d comes where %d belongs", n, i)
		}
	}
}

// Old pictures that come no faster than they play are not waited for when the reserve
// would not last, and are when it does.
func TestTSSpliceWaitsNoLongerThanTheReserve(t *testing.T) {
	for reserve, want := range map[time.Duration]time.Duration{5 * time.Second: time.Second, 40 * time.Second: 35 * time.Second} {
		sp := newTSSplicer()
		now := time.Unix(1000, 0)
		sp.arrive(now)
		out, _ := sp.feed(showing(0, 900, 900000, false), nil, 0)
		before := len(out)
		sp.reconnect(true)
		sp.again.reserve = reserve
		stream, began := showing(0, 1200, 5000, false), now
		for i := 0; i < len(stream) && len(out) == before; i += 4 * tsPacket {
			now = now.Add(40 * time.Millisecond)
			sp.arrive(now)
			more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
			out = append(out, more...)
		}
		if waited := now.Sub(began); len(out) == before || waited < want || waited > want+3*time.Second {
			t.Fatalf("with %v saved it waited %v, got %d bytes", reserve, waited, len(out)-before)
		}
		if sp.joinedOnce(t).continued != (reserve > 35*time.Second) {
			t.Fatalf("with %v saved it entered elsewhere", reserve)
		}
	}
}

// On the old clock the times tell what was shown. However much that is, the new
// connection is not entered in the middle of it. The provider pauses meanwhile.
func TestTSSpliceOldPicturesNeverCountTowardsGivingUp(t *testing.T) {
	for name, clock := range map[string]int64{"same clock": 900000 + 100*3600, "another clock": 5000} {
		for _, dedupe := range []bool{true, false} {
			sp := newTSSplicer()
			now := time.Unix(1000, 0)
			sp.arrive(now)
			out, _ := sp.feed(showing(0, 900, 900000, false), nil, 0)
			sp.reconnect(dedupe)
			stream, most := showing(100, 1000, clock, false), 0
			for i := 0; i < len(stream); i += 4 * tsPacket {
				if now = now.Add(time.Millisecond); i == 200*4*tsPacket {
					now = now.Add(9 * time.Second)
				}
				sp.arrive(now)
				more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
				out = append(out, more...)
				if sp.seeking {
					most = max(most, sp.seekBytes)
				}
			}
			if most > 64*tsPacket {
				t.Fatalf("%s: %d bytes sent again count towards giving up", name, most)
			}
			for i, n := range shownPictures(t, out) {
				if n != i {
					t.Fatalf("%s, reserve %v: picture %d comes where %d belongs", name, dedupe, n, i)
				}
			}
		}
	}
}

// A picture cut short at the end costs at most what comes before the next full one.
func TestTSSpliceAfterATornLastPicture(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(0, 99, 900000, false), nil, 0)
	torn := showing(99, 101, 900000+99*3600, false)
	torn[2*tsPacket-1] ^= 0xff // not the picture the provider sends again
	more, _ := sp.feed(torn, nil, int64(len(out)))
	out = append(out, more...)
	sp.reconnect(true)
	stream := showing(60, 400, 5000, false)
	for i := 0; i < len(stream); i += 4 * tsPacket {
		now = now.Add(10 * time.Millisecond)
		sp.arrive(now)
		more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
		out = append(out, more...)
	}
	shown := shownPictures(t, out)
	for i := 1; i < len(shown); i++ {
		if d := shown[i] - shown[i-1]; d != 1 && (i < 99 || d < 1 || d > 13) {
			t.Fatalf("picture %d comes after %d", shown[i], shown[i-1])
		}
	}
	if last := shown[len(shown)-1]; last < 395 {
		t.Fatalf("ends at picture %d", last)
	}
}

// A connection replaced soon after the tune begins with much that was never shown, and
// takes its time to send it. What is known lies behind that.
func TestTSSpliceSoonAfterTheTune(t *testing.T) {
	for name, tc := range map[string]struct {
		clock int64
		step  time.Duration // for one picture
	}{
		"another clock, known after most of a second":    {5000, 1400 * time.Microsecond},
		"another clock, older pictures come for seconds": {5000, 6 * time.Millisecond},
		"same clock, sent only twice as fast":            {9000000 - 625*3600, 20 * time.Millisecond},
		"same clock, older pictures come for seconds":    {9000000 - 625*3600, 6 * time.Millisecond},
	} {
		sp := newTSSplicer()
		now := time.Unix(1000, 0)
		sp.arrive(now)
		out, _ := sp.feed(showing(625, 1125, 9000000, false), nil, 0)
		sp.reconnect(true)
		sp.again.reserve = 30 * time.Second
		stream := showing(0, 1300, tc.clock, false)
		for i := 0; i < len(stream); i += 4 * tsPacket {
			now = now.Add(tc.step)
			sp.arrive(now)
			more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
			out = append(out, more...)
			if sp.seekBytes > 64*tsPacket {
				t.Fatalf("%s: %d bytes sent again count towards giving up", name, sp.seekBytes)
			}
		}
		for i, n := range shownPictures(t, out) {
			if n != 625+i {
				t.Fatalf("%s: picture %d comes where %d belongs", name, n, 625+i)
			}
		}
	}
}

// The new connection may begin with the very last picture shown.
func TestTSSpliceBeginsAtTheLastPicture(t *testing.T) {
	sp := newTSSplicer()
	out, _ := sp.feed(showing(0, 98, 900000, false), nil, 0) // the last one is not whole yet
	sp.reconnect(true)
	more, _ := sp.feed(showing(96, 200, 5000, false), nil, int64(len(out)))
	for i, n := range shownPictures(t, append(out, more...)) {
		if n != i {
			t.Fatalf("picture %d comes where %d belongs", n, i)
		}
	}
}

// Live pictures come as they play, even when the clock of the new connection began
// anew a little before the old one's. They are entered after a second at most.
func TestTSSpliceEntersLivePicturesSoon(t *testing.T) {
	for _, clock := range []int64{5000, 2700000 - 30*90000 + 5000} {
		sp := newTSSplicer()
		now := time.Unix(1000, 0)
		sp.arrive(now)
		out, _ := sp.feed(showing(0, 300, 2700000, false), nil, 0)
		before := len(out)
		sp.reconnect(true)
		sp.again.reserve = 20 * time.Second
		stream, began := showing(500, 800, clock, false), now
		for i := 0; i < len(stream) && len(out) == before; i += 4 * tsPacket {
			now = now.Add(40 * time.Millisecond)
			sp.arrive(now)
			more, _ := sp.feed(stream[i:min(i+4*tsPacket, len(stream))], nil, int64(len(out)))
			out = append(out, more...)
		}
		if waited := now.Sub(began); len(out) == before || waited > 1600*time.Millisecond {
			t.Fatalf("waited %v, got %d bytes", waited, len(out)-before)
		}
		if shown := shownPictures(t, out); shown[len(shown)-1] > 540 {
			t.Fatalf("begins at picture %d", shown[len(shown)-1])
		}
	}
}

// Black pictures look like the black ones before. Where the clock goes on, a later time
// tells that they are new, and they are entered at once.
func TestTSSpliceTakesLaterPicturesForNew(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(0, 100, 900000, false), nil, 0)
	before := len(out)
	sp.reconnect(true)
	now = now.Add(time.Second)
	sp.arrive(now)
	out, _ = sp.feed(showing(0, 60, 900000+300*3600, false), out, int64(len(out))) // the same pictures, later
	if got := len(shownPictures(t, out[before:])); got < 59 {
		t.Fatalf("%d of 60 later pictures went on", got)
	}
}

// The provider may fall silent while new pictures are kept for a comparison.
func TestTSSpliceReleasesWhatIsKept(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(0, 100, 900000, false), nil, 0)
	before := len(out)
	sp.reconnect(true)
	now = now.Add(time.Second)
	sp.arrive(now)
	out, _ = sp.feed(showing(240, 360, 50000000, false), out, int64(len(out)))
	if len(out) != before || sp.stuck(now) {
		t.Fatal("new pictures on another clock were not compared first")
	}
	if now = now.Add(tsResentWait); !sp.stuck(now) {
		t.Fatal("nobody notices that they are kept")
	}
	more, marks := sp.release(int64(len(out)))
	out = append(out, more...)
	if len(marks) == 0 || sp.seeking || sp.stuck(now) {
		t.Fatal("they are still kept")
	}
	sp.arrive(now.Add(time.Second))
	more, _ = sp.feed(showing(360, 400, 50000000+120*3600, false), nil, int64(len(out)))
	shown := shownPictures(t, append(out, more...))
	if want := 99 + 159; len(shown) < want-1 {
		t.Fatalf("%d pictures shown, want %d", len(shown), want)
	}
}

// Each connection's clock begins at the same value. A picture can then come at the very
// time it once had on an earlier connection, which says nothing about the last one.
func TestTSSpliceTrustsOnlyTheLastClock(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	var out []byte
	for i, r := range [][2]int{{0, 100}, {24, 200}, {0, 300}, {240, 400}} {
		if i > 0 {
			sp.reconnect(true)
		}
		stream := showing(r[0], r[1], 5000, false)
		for j := 0; j < len(stream); j += 4 * tsPacket {
			now = now.Add(time.Millisecond)
			sp.arrive(now)
			more, _ := sp.feed(stream[j:min(j+4*tsPacket, len(stream))], nil, int64(len(out)))
			out = append(out, more...)
		}
	}
	shown := shownPictures(t, out)
	for i, n := range shown {
		if n != i {
			t.Fatalf("picture %d comes where %d belongs", n, i)
		}
	}
	if len(shown) < 398 {
		t.Fatalf("%d pictures shown", len(shown))
	}
}

// Behind known pictures a connection can go on with others and never send a full one.
// It is relayed in the end, as if nothing had been known.
func TestTSSpliceGivesUpWithoutAFullPicture(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	sp.arrive(now)
	out, _ := sp.feed(showing(0, 100, 900000, false), nil, 0)
	before := len(out)
	sp.reconnect(true)
	g := &tsGen{cc: map[int]byte{}, dts: 50000000, frame: 1, gop: 1 << 30}
	filler := bytes.Repeat(g.pkt(0x100, false, nil, bytes.Repeat([]byte{7}, 184)), 2000)
	stream := showing(12, 60, 50000000, false)
	for sent := 0; len(out) == before; sent += len(stream) {
		if sent > 3*tsSeekLimit {
			t.Fatalf("nothing comes after %d bytes", sent)
		}
		now = now.Add(40 * time.Millisecond)
		sp.arrive(now)
		more, _ := sp.feed(stream, nil, int64(len(out)))
		out = append(out, more...)
		stream = append(g.next(), filler...)
	}
}

// Readers without a reserve are taken on by the pictures alone. The clock is still the
// old one for the connection after that.
func TestTSSpliceKeepsTheClockWithoutAReserve(t *testing.T) {
	sp := newTSSplicer()
	now := time.Unix(1000, 0)
	for i, r := range [][2]int{{0, 100}, {24, 200}} {
		if i > 0 {
			sp.reconnect(false)
		}
		now = now.Add(time.Millisecond)
		sp.arrive(now)
		sp.feed(showing(r[0], r[1], 900000+int64(r[0])*3600, false), nil, 0)
	}
	if sp.shown.clock != 0 {
		t.Fatal("the clock is taken for a new one")
	}
}

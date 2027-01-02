package livetv

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// describedKey is a keyframe of a 1280x720 channel with its parameter sets.
func (g *tsGen) describedKey(described bool) []byte {
	nals := []byte{0, 0, 0, 1, 0x09, 0xf0}
	if described {
		nals = append(nals, 0, 0, 0, 1, 0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83, 0x19, 0x60,
			0, 0, 0, 1, 0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0)
	}
	adapt := pcrField(g.dts - 63000)
	adapt[0] |= 0x40
	out := g.psi()
	out = append(out, g.pkt(g.video(), true, adapt, append(pesHeader(0xe0, g.dts+3600, g.dts), append(nals, 0, 0, 1, 0x65)...))...)
	out = append(out, g.pkt(g.video(), false, nil, make([]byte, 184))...)
	out = append(out, g.pkt(0x101, true, nil, append(pesHeader(0xc0, g.dts, g.dts), 0xff, 0xf1))...)
	g.frame++
	g.dts += 3600
	return out
}

// What a card is judged by: the film that went into its converter since the first full
// picture that says how large it is. Pieces before it, a provider's pause and what
// another reader has taken are not the card's.
func TestOnlyPicturesThatWentInCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gen := &tsGen{cc: map[int]byte{}, gop: 25, dts: 900000}
		tap, feed := keyStartTap()
		second := func(described bool) {
			feed(gen.describedKey(described))
			for range 24 {
				feed(gen.next())
			}
		}
		gen.frame = 1 // begins between two keyframes, without a word about the picture
		feed(gen.psi())
		for range 24 {
			feed(gen.next())
		}
		second(false)
		g := &inputGrant{ctx: t.Context(), tap: tap}
		s, ss := &Service{}, &session{}
		s.inputRelay.health.Store(ss, g)
		began := time.Now()
		given := func() (time.Duration, time.Time) { return s.inputGiven(ss)(began) }

		tap.mu.Lock()
		reader, ahead := tap.addReaderLocked(g, 0), tap.addReaderLocked(&inputGrant{ctx: t.Context()}, 0)
		tap.mu.Unlock()
		read := func(rd *tapReader) {
			buf := make([]byte, 1000) // smaller than a picture's packets
			for rd.off < tap.written {
				if _, _, err := tap.readAs(t.Context(), rd, rd.off, buf); err != nil {
					t.Fatal(err)
				}
			}
		}
		read(reader)
		if media, first := given(); media != 0 || !first.IsZero() {
			t.Fatalf("%v since %v without a picture that says how large it is", media, first)
		}
		for range 4 {
			second(true)
		}
		read(ahead)
		if media, _ := given(); media != 0 {
			t.Fatalf("%v that another reader has taken", media)
		}
		time.Sleep(time.Minute)
		at := time.Now()
		read(reader)
		media, first := given()
		if media < 3800*time.Millisecond || media > 4*time.Second || !first.Equal(at) {
			t.Fatalf("%v since %v, want just under 4 s since %v", media, first, at)
		}
		time.Sleep(time.Minute) // the provider sends nothing
		if again, _ := given(); again != media {
			t.Fatalf("%v after a pause, %v before it", again, media)
		}
		began = time.Now().Add(time.Nanosecond) // a converter that begins now has had nothing
		if media, _ := given(); media != 0 {
			t.Fatalf("%v from the converter before", media)
		}
	})
}

// A playlist's pieces count when they have gone in whole. Sound of its own is no picture.
func TestOnlyWholeVideoPiecesCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pieces := func(kind string) (out []hlsSegment) {
			for i := range 40 {
				out = append(out, hlsSegment{seq: int64(i), dur: 2 * time.Second, url: kind + string(rune('a'+i))})
			}
			return out
		}
		h := &hlsInput{lists: map[string]*hlsList{"video": {raw: "video", last: pieces("v")}, "sound": {raw: "sound", last: pieces("s")}}}
		h.demux.videoURL = "video"
		began := time.Now()
		for _, url := range []string{"sa", "sb", "unknown"} {
			h.gave(url)
		}
		if media, first := h.givenSince(began); media != 0 || !first.IsZero() {
			t.Fatalf("%v of sound since %v", media, first)
		}
		time.Sleep(time.Second)
		at := time.Now()
		h.gave("va")
		time.Sleep(time.Second)
		h.gave("vb")
		if media, first := h.givenSince(began); media != 4*time.Second || !first.Equal(at) {
			t.Fatalf("%v since %v", media, first)
		}
		if media, _ := h.givenSince(at.Add(time.Nanosecond)); media != 2*time.Second {
			t.Fatalf("%v for the converter that began between the two", media)
		}
		for i := range 40 {
			h.gave("v" + string(rune('a'+i)))
		}
		if len(h.given) > hlsGivenKept {
			t.Fatalf("keeps %d pieces", len(h.given))
		}
	})
}

type leavingHLS struct {
	core.HLSSession
	left bool
}

func (h *leavingHLS) LeftCard() bool { return h.left }

type leavingTranscoder struct {
	workingEncoder
	started []core.HLSRequest
	last    *leavingHLS
}

func (e *leavingTranscoder) StartHLS(ctx context.Context, req core.HLSRequest) (core.HLSSession, error) {
	hs, err := e.workingEncoder.StartHLS(ctx, req)
	e.started = append(e.started, req)
	e.last = &leavingHLS{HLSSession: hs}
	return e.last, err
}

// The reconnect screen and a new line to the provider start the converter again. A
// channel that a silent card has lost stays with the processor through all of them. The
// next play takes the card.
func TestAChannelThatLeftItsCardStaysAwayForThisPlay(t *testing.T) {
	ctx := t.Context()
	e := &leavingTranscoder{}
	s := testService(t, Options{Transcoder: e})
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}
	dec := core.Decision{Kind: core.DecisionTranscode, Container: transcode.ContainerMPEGTS, VideoCodec: "h264"}
	play := func(id string) (*relayProducer, func()) {
		ss := &session{info: SessionInfo{ID: id}, ctx: ctx}
		s.inputRelay.mu.Lock()
		if s.inputRelay.bySess == nil {
			s.inputRelay.bySess = map[*session]*inputGrant{}
		}
		s.inputRelay.bySess[ss] = &inputGrant{ctx: ctx, resources: map[string]*relayResource{"0": {name: "input.ts"}}}
		s.inputRelay.mu.Unlock()
		tl := newSyntheticRelayTimeline(time.Now, 2*time.Second)
		p := &relayProducer{s: s, tl: tl, log: s.logger(), ingest: newHLSIngest(tl, nil, s.logger(), 0, 2)}
		p.bind(ss)
		t.Cleanup(p.close)
		return p, func() {
			t.Helper()
			if err := p.start(ctx, info, dec, 2*time.Second, false, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	p, start := play("one")
	start()
	start() // an ordinary restart
	e.last.left = true
	start() // the same line
	p.mu.Lock()
	p.hls, p.cancel = nil, nil // as recover and the reconnect screen leave it
	p.mu.Unlock()
	start()
	start()
	_, start = play("two")
	start()
	var without []bool
	for _, req := range e.started {
		if req.LiveInputGiven == nil {
			t.Error("a converter whose input nobody can ask")
		}
		without = append(without, req.WithoutCard)
	}
	if want := []bool{false, false, true, true, true, false}; !slices.Equal(without, want) {
		t.Fatalf("without the card: %v, want %v", without, want)
	}

	// The converter that is thrown away before the new one is there counts, too.
	p, start = play("three")
	start()
	e.last.left = true
	p.retireForReplacement()
	start()
	if !e.started[len(e.started)-1].WithoutCard {
		t.Error("back on the card after the old converter was closed first")
	}
}

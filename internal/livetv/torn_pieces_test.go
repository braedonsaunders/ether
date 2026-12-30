package livetv

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Pictures that miss packets never reach a copied piece, so its decoder finds nothing wrong
// with it. The input counted them. Three such pieces in a row end the copy, in every
// container and at every size.
func TestPicturesMissingInTheInputEndACopy(t *testing.T) {
	// A piece with a + came after packets of the picture were missing.
	for _, tc := range []struct {
		name   string
		width  int
		ext    string
		pieces string
		ends   bool // with the last piece
	}{
		{"HD in MP4", 1920, "m4s", "- + + +", true},
		{"HD in a transport stream", 1920, "ts", "- + + +", true},
		{"4K in MP4", 3840, "m4s", "- + + +", true},
		{"4K in a transport stream", 3840, "ts", "- + + +", true},
		{"a sound piece in between", 1920, "m4s", "- + + - + + - +", false},
		{"in front of the first piece", 1920, "m4s", "+ + + - +", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, Options{Transcoder: &decisionTranscoder{}})
			ss := &session{ctx: t.Context(), info: SessionInfo{ID: "torn", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
			g := &inputGrant{ctx: t.Context(), cancel: func() {}}
			s.inputRelay.health.Store(ss, g)
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: tc.width, Height: tc.width * 9 / 16}}}
			container := transcode.ContainerFMP4
			if tc.ext == "ts" {
				container = transcode.ContainerMPEGTS
			}
			p := s.newRelayProducer(ss, info, core.ClientCaps{}, core.Decision{Container: container, VideoCopy: true}, 2*time.Second)
			// The list of a 4K channel promises 11 s. That does not make it wait longer.
			if want := map[int]time.Duration{1920: 2 * time.Second, 3840: 11 * time.Second}[tc.width]; p.tl.targetFloor != want {
				t.Fatalf("target %v, want %v", p.tl.targetFloor, want)
			}
			missing := int64(0)
			pieces := strings.Fields(tc.pieces)
			for i, piece := range pieces {
				if piece == "+" {
					missing += 6
				}
				g.snap.Store(&healthSnap{h: UpstreamHealth{Kind: "ts", torn: missing}})
				seg := &ownedSegment{ext: tc.ext, dur: 2 * time.Second, data: []byte("piece")}
				if tc.ext == "ts" {
					seg.format = mediaFormat{known: true, video: "hevc", width: tc.width, height: tc.width * 9 / 16}
				}
				aired, last := p.accept(seg), tc.ends && i == len(pieces)-1
				if !aired || p.damaged.Load() != last {
					t.Fatalf("piece %d: shown %v, the copy ended %v", i, aired, p.damaged.Load())
				}
				p.tl.ingest(seg)
			}
		})
	}
}

// Only what is missing in the picture counts, and only within one connection.
func TestOnlyMissingPicturePacketsAreCounted(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ts, err := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "8", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-pix_fmt", "yuv420p", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Skipf("this ffmpeg can't make the stream: %v", err)
	}
	const picture, sound = 0x100, 0x101
	// without leaves out every twentieth packet of a stream, from the middle on.
	without := func(id int) []byte {
		var out []byte
		n := 0
		for at := 0; at+tsPacket <= len(ts); at += tsPacket {
			if pid(ts[at:]) == id && at > len(ts)/2 {
				if n++; n%20 == 0 {
					continue
				}
			}
			out = append(out, ts[at:at+tsPacket]...)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		parts [][]byte // each over a connection of its own
		torn  bool
	}{
		{"sound", [][]byte{ts}, false},
		{"the picture misses packets", [][]byte{without(picture)}, true},
		{"the sound misses packets", [][]byte{without(sound)}, false},
		{"the provider is asked again", [][]byte{ts[:len(ts)/3/tsPacket*tsPacket], ts[len(ts)/2/tsPacket*tsPacket:]}, false},
	} {
		s := newTSSplicer()
		for i, part := range tc.parts {
			if i > 0 {
				s.reconnect(true)
			}
			s.feed(slices.Clone(part), nil, 0)
		}
		if (s.torn > 0) != tc.torn {
			t.Errorf("%s: %d times, %d in all", tc.name, s.torn, s.damage)
		}
	}
}

type cardTranscoder struct {
	decisionTranscoder
	card string
}

func (c *cardTranscoder) HWAccel() core.HWAccel { return core.HWAccel{Name: c.card} }

// The processor alone falls behind with a picture above HD. That is worse than some damage.
func TestAPictureAboveHDIsNotConvertedWithoutACard(t *testing.T) {
	for _, tc := range []struct {
		card          string
		width, height int
		converts      bool
	}{
		{"none", 3840, 2160, false},
		{"", 3840, 2160, false},
		{"nvenc", 3840, 2160, true},
		{"none", 1920, 1080, true},
	} {
		p := &relayProducer{s: testService(t, Options{Transcoder: &cardTranscoder{card: tc.card}}),
			info: core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: tc.width, Height: tc.height}}}}
		if got := p.convertsInTime(); got != tc.converts {
			t.Errorf("%dx%d with card %q: %v", tc.width, tc.height, tc.card, got)
		}
	}
}

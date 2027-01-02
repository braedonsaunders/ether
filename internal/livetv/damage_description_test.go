package livetv

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// describedOnce is a stream of six one-second groups whose picture description stands in
// front of the first and the fifth only, cut in front of each group. Every group begins with
// a picture that is marked as a place to begin.
func describedOnce(t *testing.T, codec string, open bool) [][]byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("needs ffmpeg")
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), ffmpeg, append([]string{"-hide_banner", "-v", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("this ffmpeg can't make the stream: %v %s", err, out)
		}
	}
	encoder, params := "libx264", []string{"-x264-params", "keyint=25:min-keyint=25:scenecut=0:nal-hrd=vbr:aud=1"}
	if codec == "hevc" {
		encoder, params = "libx265", []string{"-x265-params", "keyint=25:min-keyint=25:scenecut=0:repeat-headers=1:log-level=none"}
	}
	if open {
		params[1] += ":open-gop=1"
	}
	whole := filepath.Join(dir, "whole.ts")
	run(slices.Concat([]string{"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25:duration=6", "-pix_fmt", "yuv420p", "-threads", "1", "-c:v", encoder, "-preset", "ultrafast", "-bf", "2", "-b:v", "1M", "-maxrate", "1M", "-bufsize", "1M"}, params, []string{whole})...)
	ts, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	pieces := splitTS(ts, 700*time.Millisecond)
	if len(pieces) != 6 {
		t.Fatalf("%d pieces", len(pieces))
	}
	for _, i := range []int{1, 2, 3, 5} {
		pieces[i] = undescribed(pieces[i], codec)
	}
	return pieces
}

// undescribed marks the descriptions in a piece as stuffing.
func undescribed(piece []byte, codec string) []byte {
	piece = slices.Clone(piece)
	for i := 0; i+3 < len(piece); i++ {
		if piece[i] != 0 || piece[i+1] != 0 || piece[i+2] != 1 {
			continue
		}
		switch n := &piece[i+3]; {
		case codec == "h264" && (*n == 0x67 || *n == 0x68):
			*n = 12
		case codec == "hevc" && (*n == 0x40 || *n == 0x42 || *n == 0x44):
			*n = 38 << 1
		}
	}
	return piece
}

// torn takes packets out of a piece where every ffmpeg notices it. A cut at any other place
// can hit a spot that decodes on without a word. In H.264 that is the middle of the
// biggest picture. An HEVC decoder is silent about that one, but not about a missing picture
// that others are built on: the biggest after the first.
func torn(t *testing.T, piece []byte, codec string) []byte {
	t.Helper()
	packets := map[int]int{}
	pid := func(at int) int { return int(piece[at+1]&0x1f)<<8 | int(piece[at+2]) }
	video := 0
	for at := 0; at+tsPacket <= len(piece); at += tsPacket {
		if packets[pid(at)]++; packets[pid(at)] > packets[video] {
			video = pid(at)
		}
	}
	var starts []int
	for at := 0; at+tsPacket <= len(piece); at += tsPacket {
		if pid(at) == video && piece[at+1]&0x40 != 0 {
			starts = append(starts, at)
		}
	}
	starts = append(starts, len(piece))
	if codec == "hevc" {
		starts = starts[1:]
	}
	from, to := 0, 0
	for i := 1; i < len(starts); i++ {
		if starts[i]-starts[i-1] > to-from {
			from, to = starts[i-1], starts[i]
		}
	}
	if codec == "h264" {
		from = (from + to) / 2 / tsPacket * tsPacket
		to = from + 6*tsPacket
	}
	if from == 0 || to > len(piece) {
		t.Fatalf("no picture to tear in %d packets", len(piece)/tsPacket)
	}
	return slices.Concat(piece[:from], piece[to:])
}

// A copied piece can begin at a picture whose description stands in the piece before. Alone
// nothing in it can be decoded, and a sound channel went to an encoder for that. It is judged
// behind the last description. What is really broken is still found.
func TestAPieceWithoutItsDescriptionIsJudgedBehindTheLastOne(t *testing.T) {
	for _, form := range []string{"h264", "hevc", "h264 open", "hevc open"} {
		t.Run(form, func(t *testing.T) {
			codec, _, open := strings.Cut(form, " ")
			pieces := describedOnce(t, codec, open)
			ffmpeg, _ := exec.LookPath("ffmpeg")
			broken := func(b []byte) []byte { return torn(t, b, codec) }
			if damaged, kinds := decodedDamage(t.Context(), ffmpeg, pieces[1]); !damaged {
				t.Fatalf("the second piece can be decoded alone: %s", kinds)
			}
			type step struct {
				data   []byte
				judged bool
				broken bool
				disc   bool
			}
			for _, tc := range []struct {
				name  string
				steps []step
			}{
				{"sound", []step{{pieces[0], true, false, false}, {pieces[1], true, false, false}, {pieces[2], true, false, false}, {pieces[3], true, false, false}, {pieces[4], true, false, false}, {pieces[5], true, false, false}}},
				{"packets are missing in the third", []step{{pieces[0], true, false, false}, {pieces[1], true, false, false}, {broken(pieces[2]), true, true, false}, {pieces[3], true, false, false}}},
				{"packets are missing in the first", []step{{broken(pieces[0]), true, true, false}, {pieces[1], true, false, false}, {pieces[2], true, false, false}}},
				{"nothing stands before", []step{{pieces[1], false, false, false}, {pieces[2], false, false, false}, {pieces[4], true, false, false}, {broken(pieces[5]), true, true, false}}},
				{"another stream in between", []step{{pieces[0], true, false, false}, {pieces[2], false, false, true}, {pieces[3], false, false, false}}},
				{"the description comes in the middle", []step{{append(append([]byte(nil), pieces[3]...), pieces[4]...), true, false, false}, {pieces[5], true, false, false}}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					p := &relayProducer{}
					for i, st := range tc.steps {
						if st.disc {
							p.description = nil
						}
						piece := p.judged(&ownedSegment{ext: "ts", data: st.data, format: mediaFormat{video: codec}})
						if (piece != nil) != st.judged {
							t.Fatalf("piece %d is judged: %v", i, piece != nil)
						}
						if piece == nil {
							continue
						}
						if damaged, kinds := decodedDamage(t.Context(), ffmpeg, piece...); damaged != st.broken {
							t.Fatalf("piece %d is broken: %v (%s)", i, damaged, kinds)
						}
					}
				})
			}
		})
	}
}

// The log says how many lines of each kind there were.
func TestDamageIsLoggedByKind(t *testing.T) {
	var scan segmentDamageScanner
	_, _ = scan.Write([]byte("[h264 @ 0x7f1] non-existing SPS 0 referenced in buffering period\n" +
		"[h264 @ 0x7f1] non-existing PPS 0 referenced\n[h264 @ 0x7f2] non-existing PPS 12 referenced\n    Last message repeated 3 times\n[h264 @ 0x7f1] no frame!\n"))
	if damaged, _ := scan.result(); !damaged || scan.kinds() != "5x non-existing PPS # referenced; 1x no frame!" {
		t.Fatalf("%v: %s", damaged, scan.kinds())
	}
	if !strings.Contains(scan.firstSample, "PPS") {
		t.Fatal(scan.firstSample)
	}
}

// Before a channel has started one damaged piece ended the copy for good. It is left out
// now, and only three in a row end the copy. The list never begins with a piece whose
// description was left out with the one before.
func TestADamagedOpeningPieceDoesNotEndTheCopy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for ffmpeg is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nif grep -q bad; then echo 'error while decoding MB 1 1' >&2; echo 'error while decoding MB 2 2' >&2; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pieces := describedOnce(t, "h264", false)
	bad := func(i int) []byte {
		stuffing := append([]byte{0x47, 0x1f, 0xff, 0x10}, "bad"...)
		return append(slices.Clone(pieces[i]), append(stuffing, make([]byte, tsPacket-len(stuffing))...)...)
	}
	type step struct {
		data  []byte
		aired bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
		ends  bool
		dur   time.Duration
		at    []time.Duration // when each comes, counted from the start
		web   bool            // a web page watches
		rests bool            // no encoder could take over a moment ago
		apple bool            // an Apple TV watches
	}{
		{"the first", []step{{bad(0), false}, {pieces[4], true}, {pieces[5], true}}, false, 0, nil, false, false, false},
		{"the first, the next relies on it", []step{{bad(0), false}, {pieces[1], false}, {pieces[4], true}}, false, 0, nil, false, false, false},
		{"the second", []step{{pieces[0], true}, {bad(4), true}, {pieces[0], true}, {bad(4), true}, {pieces[0], true}}, false, 0, nil, false, false, false},
		{"three at the start", []step{{bad(0), false}, {bad(4), false}, {bad(0), false}}, true, 0, nil, false, false, false},
		{"three later on", []step{{pieces[0], true}, {bad(4), true}, {bad(0), true}, {bad(4), false}}, true, 0, nil, false, false, false},
		// Broken from the first piece on. The encoder keeps at least half of the start.
		{"all of 2 s", []step{{bad(0), false}, {bad(4), false}}, true, 2 * time.Second, []time.Duration{1500 * time.Millisecond, 3500 * time.Millisecond}, false, false, false},
		{"the second of 4 s", []step{{pieces[0], true}, {bad(4), true}, {pieces[0], true}}, false, 4 * time.Second, []time.Duration{4 * time.Second, 8 * time.Second, 12 * time.Second}, false, false, false},
		{"all of 4 s", []step{{bad(0), false}}, true, 4 * time.Second, []time.Duration{time.Second}, false, false, false},
		// Its decoder stops for good at a damaged picture, so it never gets one. The copy
		// ends at the second in a row only, and then nothing of it follows, sound or not.
		{"a web page, one damaged piece", []step{{pieces[0], true}, {bad(4), false}, {pieces[4], true}, {bad(4), false}, {pieces[4], true}}, false, 0, nil, true, false, false},
		{"a web page, two in a row", []step{{pieces[0], true}, {bad(4), false}, {bad(0), false}, {pieces[0], false}}, true, 0, nil, true, false, false},
		// One without its description goes on from what the page did not get: it is damaged.
		{"a web page, the next relies on the one before", []step{{pieces[0], true}, {bad(4), false}, {pieces[1], false}, {pieces[4], false}}, true, 0, nil, true, false, false},
		{"a web page, no headers and no encoder", []step{{pieces[0], true}, {bad(4), false}, {pieces[1], false}, {pieces[2], false}, {pieces[4], true}}, false, 0, nil, true, true, false},
		{"a web page, the start", []step{{bad(0), false}, {pieces[4], true}}, false, 0, nil, true, false, false},
		// However little they last: the channel is running and nothing of these is listed.
		{"a web page, two short ones", []step{{pieces[0], true}, {bad(4), false}, {bad(0), false}, {pieces[0], false}}, true, time.Millisecond, nil, true, false, false},
		{"a web page, no encoder can take over", []step{{pieces[0], true}, {bad(4), false}, {bad(0), false}, {bad(4), false}, {pieces[0], true}}, false, 0, nil, true, true, false},
		// It stops at the first damaged piece and does not come back, so it gets none.
		{"an Apple TV, one damaged piece", []step{{pieces[0], true}, {bad(4), false}, {pieces[4], false}}, true, 0, nil, false, false, true},
		{"an Apple TV, no encoder can take over", []step{{pieces[0], true}, {bad(4), false}, {pieces[0], true}}, false, 0, nil, false, true, true},
		{"an Apple TV, the start", []step{{bad(0), false}, {pieces[4], true}}, false, 0, nil, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t, Options{Transcoder: &decoderAt{path: bin}})
			ss := &session{ctx: t.Context(), info: SessionInfo{ID: "opening", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
			info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
			var caps core.ClientCaps
			if tc.web {
				caps.Product = "Jellyfin Web"
			}
			if tc.apple {
				caps = core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"}
			}
			p := s.newRelayProducer(ss, info, caps, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
			if tc.rests {
				p.damageRetryAt = time.Now().Add(time.Hour)
			}
			for i, st := range tc.steps {
				p.created = time.Now().Add(time.Hour) // however slow this machine is
				if tc.at != nil {
					p.created = time.Now().Add(-tc.at[i])
				}
				dur := cmp.Or(tc.dur, time.Second)
				if i == 1 && (tc.web || tc.apple) {
					p.tl.window = []*ownedSegment{{}} // the channel is running
				}
				seg := &ownedSegment{ext: "ts", dur: dur, data: st.data, format: mediaFormat{known: true, video: "h264", width: 640, height: 360}}
				if aired := p.accept(seg); aired != st.aired {
					t.Fatalf("piece %d is shown: %v", i, aired)
				}
				from := len(tc.steps) - 1
				if tc.web || tc.apple {
					from-- // one follows the third, and finds the copy ended
				}
				// A piece kept from a web page is no producer that hangs. While no encoder can
				// take over, nothing listed is what it is, and another input gets its turn.
				if tc.web && !st.aired && i > 0 && !tc.ends && p.progress.IsZero() != tc.rests {
					t.Fatalf("piece %d left a sign of the producer: %v", i, !p.progress.IsZero())
				}
				if ended := p.damaged.Load(); ended != (tc.ends && i >= from) {
					t.Fatalf("the copy ended with piece %d: %v", i, ended)
				}
			}
		})
	}
}

// Only a sequence header makes a description. Some channels send the picture header alone
// with every picture.
func TestAPictureHeaderAloneIsNoDescription(t *testing.T) {
	sps, pps, picture := "\x00\x00\x01\x67sps", "\x00\x00\x01\x68pps", "\x00\x00\x01\x65picture"
	for es, want := range map[string]string{sps + pps + picture: sps + pps, pps + picture: "", picture + sps: ""} {
		got, known := pictureDescription([]byte(es), "h264")
		if string(got) != want || !known {
			t.Errorf("%q brings %q, known %v", es, got, known)
		}
	}
}

// A long piece takes longer to decode than a short one, and a web page's player stops at
// what the check gave up on.
func TestALongPieceIsCheckedForAWebPage(t *testing.T) {
	for _, tc := range []struct {
		web         bool
		piece, want time.Duration
	}{
		{true, 9 * time.Second, 3 * time.Second},
		{true, 1500 * time.Millisecond, 700 * time.Millisecond},
		{true, time.Hour, 4 * time.Second},
		{false, 9 * time.Second, 700 * time.Millisecond},
	} {
		if got := damageCheckWait(tc.web, tc.piece); got != tc.want {
			t.Errorf("web %v, a piece of %v is given %v", tc.web, tc.piece, got)
		}
	}
}

// A producer started for the next programme of a channel begins with a clean state: what
// was damaged before it does not keep its pieces from a web page.
func TestAWebPageGetsTheNextProgramme(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for ffmpeg is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nif grep -q bad; then echo 'error while decoding MB 1 1' >&2; echo 'error while decoding MB 2 2' >&2; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pieces := describedOnce(t, "h264", false)
	stuffing := append([]byte{0x47, 0x1f, 0xff, 0x10}, "bad"...)
	bad := append(slices.Clone(pieces[0]), append(stuffing, make([]byte, tsPacket-len(stuffing))...)...)
	s := testService(t, Options{Transcoder: &decoderAt{path: bin}})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "programmes", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	copied := core.Decision{Container: "mpegts", VideoCopy: true}
	p := s.newRelayProducer(ss, info, core.ClientCaps{Product: "Jellyfin Web"}, copied, 2*time.Second)
	p.created = time.Now().Add(time.Hour) // however slow this machine is
	piece := func(data []byte) *ownedSegment {
		return &ownedSegment{ext: "ts", dur: time.Second, data: data, format: mediaFormat{known: true, video: "h264", width: 640, height: 360}}
	}
	for programme := range 3 {
		p.escalated = true // the programme before went to an encoder
		if err := p.adoptLaunch(relayLaunch{id: fmt.Sprint(programme), hls: &fakeHLS{}, cancel: func() {}}, info, copied, 2*time.Second, false); err != nil {
			t.Fatal(err)
		}
		p.tl.window = nil // its first piece is judged as an opening one
		if !p.accept(piece(pieces[0])) {
			t.Fatalf("programme %d: its sound first piece is not listed", programme)
		}
		p.tl.window = []*ownedSegment{{}} // the channel is running
		first, again := p.accept(piece(bad)), p.accept(piece(bad))
		if first || again || !p.damaged.Load() {
			t.Fatalf("programme %d: two damaged pieces in a row did not end its copy", programme)
		}
	}
	p.tl.window = nil
}

// A copy whose groups lean on the one before (an open group of pictures) is sound, cut in
// front of any of them: an Apple TV, for which one damaged piece ends the copy, keeps it.
func TestAHealthyOpenGroupSourceStaysACopyOnAnAppleTV(t *testing.T) {
	pieces := describedOnce(t, "h264", true)
	ffmpeg, _ := exec.LookPath("ffmpeg")
	s := testService(t, Options{Transcoder: &decoderAt{path: ffmpeg}})
	ss := &session{ctx: t.Context(), info: SessionInfo{ID: "open", Channel: Channel{ID: "c"}}, inputSource: StreamSource{ID: "src"}}
	info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264"}}}
	p := s.newRelayProducer(ss, info, core.ClientCaps{Protocol: "plex", Product: "Plex for Apple TV", Platform: "tvOS"}, core.Decision{Container: "mpegts", VideoCopy: true}, 2*time.Second)
	p.created = time.Now().Add(time.Hour) // however slow this machine is
	if !p.stopsAtDamage {
		t.Fatal("this player is not taken for one that stops at damage")
	}
	for i, data := range pieces {
		if i == 1 {
			p.tl.window = []*ownedSegment{{}} // the channel is running
		}
		seg := &ownedSegment{ext: "ts", dur: time.Second, data: data, format: mediaFormat{known: true, video: "h264", width: 640, height: 360}}
		if !p.accept(seg) || p.damaged.Load() {
			t.Fatalf("sound piece %d is taken for damaged", i)
		}
	}
	p.tl.window = nil
}

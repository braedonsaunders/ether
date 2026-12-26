package transcode

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
)

// What the bundled ffmpeg writes when it finds no picture and copies E-AC-3 into fMP4.
const emptyEAC3Run = `[fc#0 @ 0x1] [vo0->#0:0 @ 0x2] No filtered frames for output stream, trying to initialize anyway.
[mp4 @ 0x3] track 1: codec frame size is not set
[mp4 @ 0x3] Cannot write moov atom before EAC3 packets parsed.
    Last message repeated 5 times
[out#0/hls @ 0x4] Output file is empty, nothing was encoded(check -ss / -t / -frames parameters if used)`

func TestOnlyARunWithNothingElseWrongRanEmpty(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		start  int
		want   bool
	}{
		"past the end":             {emptyEAC3Run, 6, true},
		"at the first segment":     {emptyEAC3Run, 0, false},
		"the card refused":         {"[h264_cuvid @ 0x1] Error submitting packet to decoder: Generic error\n" + emptyEAC3Run, 6, false},
		"the source broke off":     {"[http @ 0x1] Stream ends prematurely at 512, should be 34183\n" + emptyEAC3Run, 6, false},
		"the encoder did not open": {"[h264_qsv @ 0x1] Error initializing an internal MFX session\n" + emptyEAC3Run, 6, false},
		"nothing was said":         {"", 6, false},
	} {
		if got := (&run{startSeg: tc.start}).ranEmpty(tc.stderr); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A film whose copy ends before the segments do is over there, on a card too. The card
// isn't blamed, and nothing that was only estimated ends a film.
func TestFilmEndsWithItsCopyAndTheCardStays(t *testing.T) {
	const length = 10 * time.Minute
	for name, tc := range map[string]struct {
		dash, estimated bool
		stderr          string
		ends, blamed    bool
	}{
		"HLS":                      {stderr: emptyEAC3Run, ends: true},
		"DASH":                     {dash: true, stderr: emptyEAC3Run, ends: true},
		"HLS, only an estimate":    {estimated: true, stderr: emptyEAC3Run},
		"DASH, only an estimate":   {dash: true, estimated: true, stderr: emptyEAC3Run},
		"HLS, a fault of the card": {stderr: "[h264_videotoolbox @ 0x1] Error: cannot create compression session: -12902", blamed: true},
	} {
		t.Run(name, func(t *testing.T) {
			fr := newFakeRunner()
			m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(4*time.Second, 0, 0))
			req := transcodeRequest(t, "end")
			req.Info.Duration, req.Info.Estimated = length, tc.estimated
			if tc.dash {
				req.Protocol, req.Decision.Container = core.ProtocolDASH, ContainerFMP4
			}
			s := startSession(t, m, req)
			empty := s.total - 4 // the picture ends here, some seconds before the film should
			fr.mu.Lock()
			fr.failStart = func(args []string) (string, bool) {
				at, _ := strconv.ParseFloat(argValue(args, "-ss"), 64)
				// The processor begins to read up to four seconds before the segment.
				return tc.stderr, at > s.segStart(empty).Seconds()-4 && (!tc.blamed || argValue(args, "-c:v") != "libx264")
			}
			fr.mu.Unlock()
			ask := func(n int) int {
				if tc.dash {
					return media(t, s, 0, n).Code
				}
				return get(t, s, n).Code
			}
			if code := ask(0); code != http.StatusOK {
				t.Fatalf("the first segment: %d", code)
			}
			ended := false
			for n := empty; n < s.total && !ended; n++ {
				code := ask(n)
				ended = code == http.StatusNotFound
				if tc.ends && code == http.StatusBadGateway {
					t.Fatalf("segment %d of %d: %d", n, s.total, code)
				}
			}
			if ended != tc.ends {
				t.Errorf("the film ended: %v", ended)
			}
			m.mu.Lock()
			blamed := len(m.hwFailed) != 0
			m.mu.Unlock()
			if blamed != tc.blamed {
				t.Errorf("the card is set aside: %v", blamed)
			}
			s.mu.Lock()
			moved := s.forceCPU
			s.mu.Unlock()
			if moved && !tc.blamed {
				t.Errorf("the processor took over")
			}
		})
	}
}

// The segments of the first copy that a shorter one doesn't reach are the end. A copy
// that is longer again takes the end back.
func TestALongerCopyTakesTheEndBack(t *testing.T) {
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(4*time.Second, 0, 0))
	req := transcodeRequest(t, "again")
	s := startSession(t, m, req)
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("the first segment: %d", r.Code)
	}
	short := req.Info
	short.Duration = 9 * time.Minute
	last := s.total - 2
	for _, tc := range []struct {
		input string
		info  core.MediaInfo
		want  int
	}{{"http://127.0.0.1:1/source/short", short, http.StatusNotFound}, {"http://127.0.0.1:1/source/long", req.Info, http.StatusOK}} {
		if err := s.SwapInput(t.Context(), tc.input, tc.info, time.Minute); err != nil {
			t.Fatal(err)
		}
		if r := get(t, s, last); r.Code != tc.want {
			t.Errorf("%s: segment %d of %d: %d, want %d", tc.input, last, s.total, r.Code, tc.want)
		}
	}
}

// A card that finds no picture after a jump and says nothing, or even ends well: the
// processor looks at the same place. It goes on when it finds one, and the card is set
// aside. When it finds none either, or nothing but sound, the card keeps its place and
// nobody asks for ever.
func TestTheProcessorLooksWhereACardFoundNothing(t *testing.T) {
	const nothing, sound, picture = "nothing", "sound", "a picture"
	for name, dash := range map[string]bool{"HLS": false, "DASH": true} {
		for _, endsWell := range []bool{false, true} {
			for _, finds := range []string{picture, sound, nothing} {
				t.Run(fmt.Sprintf("%s, ends well %v, the processor finds %s", name, endsWell, finds), func(t *testing.T) {
					fr := newFakeRunner()
					silent := func(args []string) bool {
						at, _ := strconv.ParseFloat(argValue(args, "-ss"), 64)
						return at > 60 && (finds == nothing || argValue(args, "-c:v") != "libx264")
					}
					if endsWell {
						fr.empty = silent
					} else {
						fr.failStart = func(args []string) (string, bool) { return emptyEAC3Run, silent(args) }
					}
					fr.soundOnly = func(args []string) bool { return finds == sound && argValue(args, "-c:v") == "libx264" }
					bus, rec := events.NewTestBus(t)
					m := newTestManager(t, fr, config.Transcode{HWAccel: "auto"}, WithBuffering(4*time.Second, 0, 0), WithEvents(bus))
					req := transcodeRequest(t, "silent")
					if dash {
						req.Protocol, req.Decision.Container = core.ProtocolDASH, ContainerFMP4
					}
					s := startSession(t, m, req)
					fr.mu.Lock()
					fr.lastSeg, fr.dashEnd = s.total-1, req.Info.Duration
					fr.mu.Unlock()
					ask := func(n int) int {
						if dash {
							return media(t, s, 0, n).Code
						}
						return get(t, s, n).Code
					}
					if code := ask(0); code != http.StatusOK {
						t.Fatalf("the first segment: %d", code)
					}
					before := fr.startCount()
					code := ask(s.total / 2)
					if plays := code == http.StatusOK; plays != (finds != nothing) {
						t.Fatalf("the middle of the film: %d", code)
					}
					if n := fr.startCount() - before; n > 5 {
						t.Errorf("the converter started %d times", n)
					}
					if finds == picture {
						rec.WaitFor(t, events.EventPlaybackTranscodeFallback, time.Minute)
						waitFor(t, "the card is set aside", func() bool { return cardsAside(m) > 0 })
						if enc := argValue(fr.lastStart(), "-c:v"); enc != "libx264" {
							t.Errorf("goes on with %s", enc)
						}
						return
					}
					waitFor(t, "the card has its place back", func() bool {
						s.mu.Lock()
						defer s.mu.Unlock()
						return s.silentCard.hw == nil && !s.forceCPU
					})
					if cardsAside(m) != 0 {
						t.Error("the card is set aside")
					}
				})
			}
		}
	}
}

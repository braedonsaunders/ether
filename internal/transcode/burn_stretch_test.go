package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// burnFilm is a film of half an hour with a SubRip line every six seconds. The
// line at 0:57 stands until 1:04, over the end of the first stretch, and the one
// at 5:57 until 6:04, over the end of the second.
func burnFilm(t *testing.T, indexed bool) (file []byte, info core.MediaInfo) {
	t.Helper()
	shown := make(map[int]int)
	for at := 3; at < 1800; at += 6 {
		shown[at] = 2
	}
	shown[57], shown[357] = 7, 7
	return burnFilmOf(t, indexed, shown)
}

// burnFilmOf takes the lines by the second they begin and how long they stand.
func burnFilmOf(t *testing.T, indexed bool, stands map[int]int) (file []byte, info core.MediaInfo) {
	t.Helper()
	var lines []testLine
	for _, at := range slices.Sorted(maps.Keys(stands)) {
		shown := stands[at]
		lines = append(lines, testLine{track: 2, at: uint64(at) * 1000, dur: uint64(shown) * 1000, text: fmt.Appendf(nil, "line-%04d", at), indexed: indexed, video: 100 << 10})
	}
	info = core.MediaInfo{Container: ContainerMatroska, Duration: 30 * time.Minute, BitrateKbps: 4000, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080, FrameRate: 24, PixelFormat: "yuv420p"},
		{Index: 1, Type: "subtitle", Codec: "subrip", Language: "en"},
	}}
	var frames map[uint64]int
	if indexed {
		frames = map[uint64]int{2: len(lines)}
	}
	return testMKV(t, lines, frames), info
}

type burnSource struct {
	*httptest.Server
	requests, bytes atomic.Int64
	refuse          atomic.Bool
	refused         atomic.Int64
}

func serveBurnFilm(t *testing.T, file []byte) *burnSource {
	t.Helper()
	src := &burnSource{}
	src.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src.requests.Add(1)
		if src.refuse.Load() {
			src.refused.Add(1)
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		rec := httptest.NewRecorder()
		http.ServeContent(rec, r, "film.mkv", time.Time{}, bytes.NewReader(file))
		src.bytes.Add(int64(rec.Body.Len()))
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(src.Close)
	return src
}

func burnRequest(id, url string, info core.MediaInfo) core.HLSRequest {
	return core.HLSRequest{SessionID: id, ReleaseID: "film", InputURL: url, Info: info,
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", BitrateKbps: 4000,
			AudioStream: -1, SubtitleStream: 1, BurnSubtitles: true}}
}

var (
	burnScriptValue = regexp.MustCompile(`subtitles=filename=((?:\\.|[^\\,;\[\]])+)`)
	filterOption    = regexp.MustCompile(`^(?:\\.|[^\\:])+`)
	filterEscape    = regexp.MustCompile(`\\(.)`)
)

// burnScriptPath reads the script's path out of a filter graph as FFmpeg does:
// first the graph's escaping, then the option's. A Windows path has a colon.
func burnScriptPath(graph string) string {
	m := burnScriptValue.FindStringSubmatch(graph)
	if m == nil {
		return ""
	}
	return filterEscape.ReplaceAllString(filterOption.FindString(filterEscape.ReplaceAllString(m[1], "$1")), "$1")
}

func TestBurnScriptPathIsReadAsWritten(t *testing.T) {
	for _, path := range []string{"/tmp/a film, [1]/burn.ass", `C:\Users\o'neil\burn.ass`, "C:/Users/a/burn.ass"} {
		if got := burnScriptPath("[0:0]setpts=PTS,subtitles=filename=" + escapeFilterValue(path) + ":fontsdir=x,scale=1:2[v]"); got != path {
			t.Errorf("%q is read as %q", path, got)
		}
	}
}

// burnScripts is the text each started run burned, by the segment it starts at.
func burnScripts(t *testing.T, fr *fakeRunner) (scripts []string, starts []string) {
	t.Helper()
	fr.mu.Lock()
	defer fr.mu.Unlock()
	for _, args := range fr.starts {
		path := burnScriptPath(filterGraph(args))
		if path == "" {
			t.Fatalf("run without a subtitle script: %s", filterGraph(args))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		scripts = append(scripts, string(data))
		starts = append(starts, argValue(args, "-start_number"))
	}
	return scripts, starts
}

func burnedLines(script string) []string {
	return regexp.MustCompile(`line-\d+`).FindAllString(script, -1)
}

// Burning SubRip into a film asked the source for every line of it before the
// first picture: a thousand requests at once, which a debrid service answers
// with a pause. Only the stretch being encoded is read, each line once, and no
// line is missing where one run ends and the next begins (#1857).
func TestTextBurnReadsOnlyTheStretchItEncodes(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0))
	s := startSession(t, m, core.HLSRequest{SessionID: "burn-stretch", ReleaseID: "film", InputURL: src.URL, Info: info,
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", BitrateKbps: 4000,
			AudioStream: -1, SubtitleStream: 1, BurnSubtitles: true}})
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("first segment: %d %s", r.Code, r.Body)
	}
	opening := src.requests.Load()
	t.Logf("requests before the first picture: %d of %d lines", opening, len(burnedLines(string(file))))
	if opening > 40 {
		t.Errorf("the film started after %d requests to its source", opening)
	}
	// The player goes on until the stretch after the third one is read ahead, too. Whether
	// that had begun at some earlier place is a matter of luck.
	for n := 1; n < 130; n++ {
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
	}
	waitFor(t, "the fourth stretch", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.burn.scriptFor(s.segStart(165), info.Duration) != nil
	})
	scripts, starts := burnScripts(t, fr)
	if len(scripts) != 3 || strings.Join(starts, " ") != "0 15 90" {
		t.Fatalf("runs start at segments %v, want 0, 15 and 90", starts)
	}
	for i, want := range []struct{ first, last string }{{"line-0003", "line-0057"}, {"line-0057", "line-0357"}, {"line-0357", "line-0657"}} {
		got := burnedLines(scripts[i])
		if got[0] != want.first || got[len(got)-1] != want.last {
			t.Errorf("run at segment %s burns %s to %s, want %s to %s", starts[i], got[0], got[len(got)-1], want.first, want.last)
		}
	}
	if !strings.Contains(scripts[1], "00:00:57,000 --> 00:01:04,000\nline-0057") {
		t.Errorf("the line over the join lost its time: %.200s", scripts[1])
	}
	if got, most := src.requests.Load(), int64(4*20+161); got > most {
		t.Errorf("%d requests for 161 lines", got)
	}

	// A jump back onto a join, and one into a stretch already read, ask for nothing.
	before := src.requests.Load()
	for _, n := range []int{15, 40} {
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("jump to segment %d: %d", n, r.Code)
		}
	}
	if got := src.requests.Load(); got != before {
		t.Errorf("jumps into stretches already read asked the source %d times", got-before)
	}
	// A jump to a far place reads the lines around it, with the one standing there.
	if r := get(t, s, 300); r.Code != http.StatusOK {
		t.Fatalf("jump ahead: %d", r.Code)
	}
	scripts, starts = burnScripts(t, fr)
	if got := burnedLines(scripts[len(scripts)-1]); starts[len(starts)-1] != "300" || got[0] != "line-1203" || got[len(got)-1] != "line-1257" {
		t.Errorf("jump to 20:00 burns %v from segment %s", got, starts[len(starts)-1])
	}
}

// A file that doesn't index its subtitle lines is read once, from the picture
// where the stretch begins to its end, in one request.
func TestTextBurnWithoutLineIndexReadsTheStretchInOneRequest(t *testing.T) {
	file, info := burnFilm(t, false)
	// Index the pictures: one cue every cluster, as muxers do.
	src := serveBurnFilm(t, withVideoCues(t, file))
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0))
	s := startSession(t, m, core.HLSRequest{SessionID: "burn-unindexed", ReleaseID: "film", InputURL: src.URL, Info: info, StartOffset: 10 * time.Minute,
		Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", BitrateKbps: 4000,
			AudioStream: -1, SubtitleStream: 1, BurnSubtitles: true}})
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("first segment: %d %s", r.Code, r.Body)
	}
	t.Logf("%d requests, %d of %d bytes", src.requests.Load(), src.bytes.Load(), len(file))
	scripts, _ := burnScripts(t, fr)
	if got := burnedLines(scripts[0]); len(got) != 10 || got[0] != "line-0603" || got[9] != "line-0657" {
		t.Errorf("resume at 10:00 burns %v", got)
	}
	if n, b := src.requests.Load(), src.bytes.Load(); n > 12 || b > int64(len(file))/4 {
		t.Errorf("%d requests and %d of %d bytes for one minute of the film", n, b, len(file))
	}
}

// withVideoCues gives the picture track of a testMKV file a cue per cluster. Its
// own Cues element is empty and lies before the tags; the new one goes to the
// end and the head's entry for it is changed.
func withVideoCues(t *testing.T, file []byte) []byte {
	t.Helper()
	segment := bytes.Index(file, []byte{0x18, 0x53, 0x80, 0x67}) + 12
	var points [][]byte
	for off := segment; ; {
		at := bytes.Index(file[off:], []byte{0x1f, 0x43, 0xb6, 0x75})
		if at < 0 {
			break
		}
		off += at
		_, body, _, err := ebmlElement(bytes.NewReader(file), int64(off), int64(len(file)))
		if err != nil {
			t.Fatal(err)
		}
		stamp, err := ebmlUint(bytes.NewReader(file), body+2, 8)
		if err != nil {
			t.Fatal(err)
		}
		points = append(points, ebmlEl(mkvCuePoint, 0, ebmlU(mkvCueTime, stamp),
			ebmlEl(mkvCueTrackPos, 0, ebmlU(mkvCueTrack, 1), ebmlU(mkvCueClusterPos, uint64(off-segment)))))
		off += 4
	}
	cues := ebmlEl(mkvCues, 0, points...)
	out := append(bytes.Clone(file), cues...)
	entry := bytes.Index(out, []byte{0x53, 0xac, 0x88})
	for n := 0; n < 2; n++ { // Info, Tracks, Cues
		entry += 3 + bytes.Index(out[entry+3:], []byte{0x53, 0xac, 0x88})
	}
	pos := uint64(len(file) - segment)
	for i := range 8 {
		out[entry+3+i] = byte(pos >> (8 * (7 - i)))
	}
	size := uint64(len(out) - segment)
	for i := range 7 {
		out[segment-1-i] = byte(size >> (8 * i))
	}
	return out
}

// The last line before the end of the part that is read has less behind it than
// a line's read asks for.
func TestTextBurnWithoutLineIndexReadsTheLastLineOfItsPart(t *testing.T) {
	file, info := burnFilmOf(t, false, map[int]int{3: 2, 59: 1, 75: 2, 200: 2, 900: 2})
	src := serveBurnFilm(t, withVideoCues(t, file))
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{})
	s := startSession(t, m, burnRequest("burn-last-line", src.URL, info))
	if r := get(t, s, 0); r.Code != http.StatusOK {
		t.Fatalf("first segment: %d %s", r.Code, r.Body)
	}
	scripts, _ := burnScripts(t, fr)
	if got := burnedLines(scripts[0]); !slices.Equal(got, []string{"line-0003", "line-0059"}) {
		t.Errorf("the first minute burns %v", got)
	}
}

// A sign that began minutes before a join and stands past it is in the next
// stretch too, also when nothing in the file's index says how long it stands.
func TestTextBurnKeepsALongLineOverTheJoin(t *testing.T) {
	stands := map[int]int{3: 2, 5: 420, 200: 2, 500: 2, 900: 2}
	for _, indexed := range []bool{true, false} {
		file, info := burnFilmOf(t, indexed, stands)
		if indexed {
			file = withoutCueDurations(file)
		} else {
			file = withVideoCues(t, file)
		}
		src := serveBurnFilm(t, file)
		fr := newFakeRunner()
		m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0))
		s := startSession(t, m, burnRequest("burn-long-line", src.URL, info))
		for n := 0; n < 110; n++ {
			if r := get(t, s, n); r.Code != http.StatusOK {
				t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
			}
		}
		scripts, starts := burnScripts(t, fr)
		for i, script := range scripts {
			at := 0
			fmt.Sscan(starts[i], &at)
			if has := strings.Contains(script, "00:00:05,000 --> 00:07:05,000\nline-0005"); has != (at*4 < 425) {
				t.Errorf("indexed %t: run at %d s has the line from 0:05 to 7:05: %t", indexed, at*4, has)
			}
		}
		if len(starts) < 3 {
			t.Errorf("indexed %t: only runs at %v", indexed, starts)
		}
	}
}

// A film that plays doesn't end because the source refuses the lines of its next
// stretch. They are asked for again after a rest, and none is lost if the source
// answers in time.
func TestTextBurnRefusedLinesAreReadAgainBeforeTheJoin(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0), withBurnRest(20*time.Millisecond))
	s := startSession(t, m, burnRequest("burn-refused-once", src.URL, info))
	for n := 0; n < 100; n++ {
		if n == 20 { // the second stretch runs, its lines are there
			src.refuse.Store(true)
		}
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
		if n == 60 {
			waitFor(t, "the read ahead to be refused", func() bool { return src.refused.Load() > 0 })
			src.refuse.Store(false)
		}
	}
	scripts, starts := burnScripts(t, fr)
	if strings.Join(starts, " ") != "0 15 90" {
		t.Fatalf("runs start at segments %v, want 0, 15 and 90", starts)
	}
	if got := burnedLines(scripts[2]); got[0] != "line-0357" || got[len(got)-1] != "line-0657" {
		t.Errorf("after the refusal the third run burns %s to %s", got[0], got[len(got)-1])
	}
}

// If the source never gives another line, the film still plays to its end, and
// the source is asked a limited number of times.
func TestTextBurnPlaysOnWhenLinesStayRefused(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	fr.segDelay = time.Millisecond
	var scans atomic.Int64
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-c:s") == "" {
			return errUnhandled
		}
		scans.Add(1)
		return errors.New("input/output error")
	}
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0), withBurnRest(20*time.Millisecond))
	s := startSession(t, m, burnRequest("burn-refused", src.URL, info))
	for n := 0; n < 450; n++ {
		if n == 5 {
			src.refuse.Store(true)
		}
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
	}
	scripts, _ := burnScripts(t, fr)
	last := scripts[len(scripts)-1]
	if len(burnedLines(last)) != 0 || !strings.Contains(last, "[Events]") {
		t.Errorf("the last run's script: %q", last)
	}
	// Per run: three reads ahead, at most three waits and the player's own
	// question, each stopped at the first refusal of up to four reads.
	asked, runs := src.refused.Load()+scans.Load(), int64(len(scripts))
	t.Logf("%d runs, %d refused requests and %d scans", runs, src.refused.Load(), scans.Load())
	if most := runs * (burnAheadTries + burnAheadTries + 1) * (burnReaders + 1); runs > 32 || asked > most {
		t.Errorf("%d runs asked a refusing source %d times, at most %d", runs, asked, most)
	}
}

// Each start that steps back for its lines hands what waits for it to the next one
// at the same place. A player that watched straight on was told "superseded by a
// newer request" there. A start at another place still replaces it.
func TestTextBurnStartsTakeOverFromEachOther(t *testing.T) {
	s := &Session{runSeq: 4, burn: &burnTrack{}}
	next := func(samePlace bool) {
		s.burn.takeOverLocked(s.runSeq, s.runSeq+1, samePlace)
		s.runSeq++
	}
	s.burn.stepBackLocked(4)
	next(true)
	s.burn.stepBackLocked(5)
	next(true)
	for run, want := range map[int]bool{0: false, 3: true, 4: false, 5: false, 6: false} {
		if got := s.overtakenLocked(run); got != want {
			t.Errorf("start 6 replaced start %d: %t, want %t", run, got, want)
		}
	}
	next(true) // start 6 didn't step back
	if !s.overtakenLocked(6) || !s.overtakenLocked(4) {
		t.Error("a start that ran wasn't replaced by the next one")
	}
	s.burn.stepBackLocked(7)
	next(false)
	if !s.overtakenLocked(7) {
		t.Error("a jump to another place didn't replace the start that waits for its lines")
	}
}

// The timer for the next try can end while the last start is just stepping back,
// and then starts nothing. The player that waits asks again itself.
func TestTextBurnWaitingPlayerAsksAgainItself(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	fr.segDelay = 5 * time.Millisecond
	fr.runFunc = func(_ context.Context, cmd Command) error {
		if argValue(cmd.Args, "-c:s") == "" {
			return errUnhandled
		}
		return errors.New("input/output error")
	}
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0), withBurnRest(20*time.Millisecond))
	s := startSession(t, m, burnRequest("burn-lost-timer", src.URL, info))
	src.refuse.Store(true)
	s.mu.Lock()
	s.burn.startDue = 15 + 1 // as if the timer for the second stretch was still to come
	s.mu.Unlock()
	for n := range 17 {
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
	}
}

// Two requests that wait for the same lines don't drive each other round: a start
// that steps back wakes both, and neither tries again before the source may be asked.
func TestTextBurnWaitingRequestsDontDriveEachOther(t *testing.T) {
	for name, second := range map[string]int{"the same piece": 15, "the next piece": 16} {
		t.Run(name, func(t *testing.T) {
			file, info := burnFilm(t, true)
			src := serveBurnFilm(t, file)
			fr := newFakeRunner()
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-c:s") == "" {
					return errUnhandled
				}
				return errors.New("input/output error")
			}
			m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0), withBurnRest(time.Second))
			req := burnRequest("burn-two-wait", src.URL, info)
			req.Decision.Container = ContainerFMP4
			s := startSession(t, m, req)
			src.refuse.Store(true)
			for n := range 15 {
				if r := get(t, s, n); r.Code != http.StatusOK {
					t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
				}
			}
			var both sync.WaitGroup
			for _, n := range []int{15, second} {
				both.Go(func() {
					w := httptest.NewRecorder()
					s.ServeSegment(w, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), n)
					if w.Code != http.StatusOK {
						t.Errorf("segment %d: %d %s", n, w.Code, w.Body)
					}
				})
			}
			both.Wait()
			s.mu.Lock()
			starts := s.runSeq
			s.mu.Unlock()
			t.Logf("%d starts", starts)
			if starts > 16 {
				t.Errorf("two waiting requests made %d starts", starts)
			}
		})
	}
}

// A film that hasn't shown anything yet fails with the source's own waiting
// time, so that another copy can be tried.
func TestTextBurnRefusedAtTheStartNamesTheWait(t *testing.T) {
	file, info := burnFilm(t, true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "240")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	_ = file
	r := burnSubtitleRange{ctx: t.Context(), input: server.URL}
	_, _, err := r.read(t.Context(), make([]byte, 1), 0)
	if at := core.SourceRetryAt(err); time.Until(at) < 3*time.Minute {
		t.Errorf("refusal without its waiting time: %v (%v)", err, at)
	}
	m := newTestManager(t, newFakeRunner(), config.Transcode{})
	if _, err := m.StartHLS(t.Context(), burnRequest("burn-refused-start", server.URL, info)); err == nil {
		t.Error("the session started without its lines")
	}
}

// The owner's own file keeps its whole track in one script and one run.
func TestTextBurnReadsAnOwnFileWhole(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{}, WithBuffering(2*time.Minute, 0, 0))
	req := burnRequest("burn-own", src.URL, info)
	req.ReleaseID = "local:7"
	s := startSession(t, m, req)
	for n := 0; n < 100; n++ {
		if r := get(t, s, n); r.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
	}
	scripts, starts := burnScripts(t, fr)
	if len(starts) != 1 || len(burnedLines(scripts[0])) != 300 {
		t.Errorf("runs at %v, %d lines in the first", starts, len(burnedLines(scripts[0])))
	}
}

// A join is not a new admission: a waiting viewer doesn't get the slot, and an
// encoder that measured a little slow goes on in the same quality.
func TestTextBurnJoinKeepsTheEncoder(t *testing.T) {
	file, info := burnFilm(t, true)
	src := serveBurnFilm(t, file)
	fr := newFakeRunner()
	m := newTestManager(t, fr, config.Transcode{HWAccel: "none", MaxTranscodes: 1}, WithBuffering(2*time.Minute, 0, 0))
	req := burnRequest("burn-join", src.URL, info)
	req.LazyStart, req.Continuous, req.AdaptiveHLS = true, true, true
	req.Decision.Container = ContainerFMP4
	s := startSession(t, m, req)
	play := func(n int) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeSegment(w, mediaRequest(s, httptest.NewRequest(http.MethodGet, "/", nil), n), n)
		return w
	}
	for n := 0; n < 14; n++ {
		if w := play(n); w.Code != http.StatusOK {
			t.Fatalf("segment %d: %d %s", n, w.Code, w.Body)
		}
	}
	s.mu.Lock()
	spec := s.cur.spec
	joined := s.joinsBurnLocked(s.burn.joinAt)
	s.mu.Unlock()
	if !joined {
		t.Fatal("the first run doesn't end at a join")
	}
	m.encodeSpeedsMu.Lock()
	if m.encodeSpeeds == nil {
		m.encodeSpeeds = lru.New(lru.Options[encodeSpeedKey, encodeSpeedSample]{MaxEntries: 8})
	}
	m.encodeSpeeds.Add(m.encodeSpeedKey(spec, continuationCommand(spec), nil), encodeSpeedSample{at: time.Now(), speed: 0.9})
	m.encodeSpeedsMu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	waiting := make(chan error, 1)
	go func() {
		m.mu.Lock()
		err := m.waitViewerSlotLocked(ctx, nil, "", true, false)
		m.mu.Unlock()
		waiting <- err
	}()
	defer func() { cancel(); <-waiting }()
	waitFor(t, "another viewer in the queue", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.slotViewers.Len() > 0
	})
	for n := 14; n < 40; n++ {
		if w := play(n); w.Code != http.StatusOK {
			t.Fatalf("segment %d across the join: %d %s", n, w.Code, w.Body)
		}
	}
	_, starts := burnScripts(t, fr)
	s.mu.Lock()
	height, before := s.cur.spec.Decision.MaxHeight, spec.Decision.MaxHeight
	s.mu.Unlock()
	if len(starts) != 2 || height != before {
		t.Errorf("runs at %v, height %d after %d", starts, height, before)
	}
}

// Fonts are read once for all stretches, and again only for a new name.
func TestTextBurnReadsFontsOnce(t *testing.T) {
	font := func(id uint64, name string) []byte {
		return ebmlEl(0x61a7, 0, ebmlS(0x466e, name), ebmlS(0x4660, "font/ttf"), ebmlU(0x46ae, id), ebmlEl(0x465c, 0, make([]byte, 60<<10)))
	}
	attachments := ebmlEl(0x1941a469, 0, font(1, "one.ttf"), font(2, "two.ttf"))
	tracks := ebmlEl(mkvTracks, 0, ebmlEl(mkvTrackEntry, 0, ebmlU(mkvTrackNumber, 1), ebmlU(mkvTrackType, 0x11), ebmlS(mkvCodecID, "S_TEXT/ASS")))
	file := append(ebmlEl(mkvEBML, 0, ebmlS(mkvDocType, "matroska")), ebmlEl(mkvSegment, 8, tracks, attachments, ebmlEl(mkvCluster, 0, ebmlU(mkvTimestamp, 0)))...)
	src := &countingReaderAt{ReaderAt: bytes.NewReader(file)}
	spec := runSpec{burn: &burnStretch{index: &burnIndex{}}}
	m := &Manager{}
	parent := t.TempDir()
	stage := func(family string) (string, int64) {
		t.Helper()
		before := src.read.Load()
		script := strings.ReplaceAll(subtitles.ASSHeader, "Arial", family)
		dir, err := m.stageStretchFonts(t.Context(), spec, "", parent, []byte(script), func() (io.ReaderAt, int64) { return src, int64(len(file)) }, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return dir, src.read.Load() - before
	}
	dir, first := stage("Arial")
	files, _ := os.ReadDir(dir)
	if len(files) != 2 || first < 120<<10 {
		t.Fatalf("%d fonts staged after %d bytes", len(files), first)
	}
	if again, n := stage("Arial"); again != dir || n != 0 {
		t.Errorf("the next stretch read %d bytes of fonts again", n)
	}
	if again, n := stage("Futura"); again != dir || n > 64<<10 {
		t.Errorf("a new name read %d bytes, the attachments again", n)
	}
}

type countingReaderAt struct {
	io.ReaderAt
	read atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.ReaderAt.ReadAt(p, off)
	c.read.Add(int64(n))
	return n, err
}

// withoutCueDurations turns every CueDuration of a testMKV file into an element
// that readers skip.
func withoutCueDurations(file []byte) []byte {
	out := bytes.Clone(file)
	cues := bytes.LastIndex(out, []byte{0x1c, 0x53, 0xbb, 0x6b})
	for i := cues; i+10 < len(out); i++ {
		if out[i] == mkvCueDuration && out[i+1] == 0x88 && out[i-10] == mkvCueRelPos && out[i-9] == 0x88 {
			out[i] = 0xec // Void
		}
	}
	return out
}

// Runs that have to join need one clock. Only libx264's B-frame delay is known
// here for every form, so any other encoder works without B-frames in such a
// session and gets the same clock and sound grid in each run. Sessions that
// don't join runs keep their encoder's own settings.
func TestJoinedRunsHaveOneClockOnEveryEncoder(t *testing.T) {
	info := mustParse(t, "mkv_pgs.json")
	last := func(args []string, flag string) string {
		value := ""
		for i := range len(args) - 1 {
			if args[i] == flag {
				value = args[i+1]
			}
		}
		return value
	}
	for _, accel := range []string{AccelNone, AccelVAAPI, AccelQSV, AccelNVENC, AccelAMF, AccelVideoToolbox} {
		for _, codec := range []string{"h264", "hevc"} {
			for _, container := range []string{ContainerMPEGTS, ContainerFMP4} {
				for _, level := range []int{0, 41} {
					if codec == "hevc" && level != 0 {
						continue
					}
					s := baseSpec(info, core.Decision{Kind: core.DecisionTranscode, VideoCodec: codec, AudioCodec: "aac", AudioStream: 1, SubtitleStream: -1, Container: container, H264Level: level})
					s.Protocol = core.ProtocolHLS
					if accel != AccelNone {
						s.Accel = core.HWAccel{Name: accel, Device: "/dev/dri/renderD128", Encoders: []string{"h264_" + accel, "hevc_" + accel}}
					}
					encoder, hardware := s.videoEncoder()
					if accel != AccelNone && !hardware {
						t.Fatalf("%s %s: encoder %s, want the card's", accel, codec, encoder)
					}
					alone := buildArgs(s)
					s.JoinedRuns = true
					joined := buildArgs(s)
					name := fmt.Sprintf("%s %s level %d", encoder, container, level)
					if encoder == "libx264" {
						if !slices.Equal(alone, joined) {
							t.Errorf("%s: joined runs change an encoder whose clock is known", name)
						}
						continue
					}
					if encoder == "libx265" {
						if !strings.Contains(last(joined, "-x265-params"), "bframes=0") {
							t.Errorf("%s: %s", name, last(joined, "-x265-params"))
						}
					} else if last(joined, "-bf") != "0" {
						t.Errorf("%s: B-frames %q across a join", name, last(joined, "-bf"))
					}
					// 1024 samples at 48 kHz, in every run: as an offset where it
					// begins later, by the encoder's own priming at zero in TS.
					if got := last(joined, "-output_ts_offset"); !strings.HasPrefix(got, "0.0213333") {
						t.Errorf("%s: a later run begins at an offset of %q", name, got)
					}
					if !strings.Contains(last(joined, "-af"), "asetpts=N+") {
						t.Errorf("%s: the sound isn't on the first run's grid: %q", name, last(joined, "-af"))
					}
				}
			}
		}
	}
}

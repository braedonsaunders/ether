package transcode

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// joinFilm is a nine-minute film with two sound tracks (AAC and AC3) and two subtitle tracks,
// so its burned-in subtitles need three runs, joined at 1:00 and 6:00. A line
// stands for 4.5 of every 7 seconds, also over both joins (0:57 and 5:58). SRT
// is track 3, ASS with a white box track 4.
const (
	joinFilmSeconds = 540
	joinFilmFPS     = 10
)

func joinLineAt(at float64) bool {
	const eps = 1e-6
	return at >= 1-eps && math.Mod(at-1+eps, 7) < 4.5
}

func genJoinFilm(t *testing.T, e *realEnv) *core.MediaInfo {
	t.Helper()
	var srt, ass strings.Builder
	ass.WriteString(deliveryASS[:strings.Index(deliveryASS, "Dialogue:")])
	for i, at := 1, 1; at < joinFilmSeconds; i, at = i+1, at+7 {
		from, to := time.Duration(at)*time.Second, time.Duration(at)*time.Second+4500*time.Millisecond
		fmt.Fprintf(&srt, "%d\n%s --> %s\n<b><font size=\"80\">WWWWWW</font></b>\n\n", i, burnSRTTime(from), burnSRTTime(to))
		fmt.Fprintf(&ass, "Dialogue: 0,0:%02d:%02d.00,0:%02d:%02d.50,Default,,0,0,0,,WWWWWWWW\n", at/60, at%60, (at+4)/60, (at+4)%60)
	}
	srtPath, assPath := filepath.Join(e.dir, "join.srt"), filepath.Join(e.dir, "join.ass")
	if os.WriteFile(srtPath, []byte(srt.String()), 0o644) != nil || os.WriteFile(assPath, []byte(ass.String()), 0o644) != nil {
		t.Fatal("write lines")
	}
	e.genAt(t, "320x180", "joins.mkv", joinFilmSeconds, "-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000", "-i", srtPath, "-i", assPath,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3", "-map", "4", "-vf", fmt.Sprintf("fps=%d", joinFilmFPS),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "50", "-c:a:0", "aac", "-c:a:1", "ac3", "-c:s", "copy")
	info, err := e.m.Probe(t.Context(), e.url("joins.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// joinRaw decodes a file through a filter, without adding or dropping frames.
func (e *realEnv) joinRaw(t *testing.T, path string, args ...string) []byte {
	t.Helper()
	full := append([]string{"-v", "error", "-i", path}, args...)
	out, err := mediaproc.CommandContext(t.Context(), 10*time.Minute, e.ffmpeg, append(full, "-")...).Output()
	if err != nil {
		t.Fatalf("decode %s: %v", filepath.Base(path), err)
	}
	return out
}

func (e *realEnv) joinTimes(t *testing.T, path, stream string) []float64 {
	t.Helper()
	out, err := mediaproc.CommandContext(t.Context(), 10*time.Minute, e.ffprobe, "-v", "error", "-select_streams", stream,
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var times []float64
	for _, f := range strings.Fields(strings.ReplaceAll(string(out), ",", " ")) {
		if v, err := strconv.ParseFloat(f, 64); err == nil {
			times = append(times, v)
		}
	}
	return times
}

const (
	joinPicture = 80 * 25
	joinBand    = 80 * 15
)

// checkJoinPicture compares every frame with the film's: the same frame, none
// missing or twice, and a line in the picture exactly when there is one.
func (e *realEnv) checkJoinPicture(t *testing.T, path, source string, start float64, lines bool) {
	t.Helper()
	pic := []string{"-map", "0:v", "-fps_mode", "passthrough", "-vf", "crop=320:100:0:0,scale=80:25,format=gray", "-f", "rawvideo"}
	band := []string{"-map", "0:v", "-fps_mode", "passthrough", "-vf", "crop=320:60:0:120,scale=80:15,format=gray", "-f", "rawvideo"}
	got, want := e.joinRaw(t, path, pic...), e.joinRaw(t, source, pic...)
	gotBand, wantBand := e.joinRaw(t, path, band...), e.joinRaw(t, source, band...)
	diff := func(a, b []byte) float64 {
		sum := 0
		for i := range a {
			sum += max(int(a[i])-int(b[i]), int(b[i])-int(a[i]))
		}
		return float64(sum) / float64(len(a))
	}
	first := int(math.Round(start * joinFilmFPS))
	frames, rest := len(got)/joinPicture, len(want)/joinPicture-first
	wrong, worst, shownMin, goneMax := 0, 0.0, math.Inf(1), 0.0
	var wrongAt []string
	for i := 0; i < min(frames, rest); i++ {
		src := (first + i) * joinPicture
		d := diff(got[i*joinPicture:(i+1)*joinPicture], want[src:src+joinPicture])
		worst = max(worst, d)
		if src >= joinPicture && src+2*joinPicture <= len(want) {
			before := diff(got[i*joinPicture:(i+1)*joinPicture], want[src-joinPicture:src])
			after := diff(got[i*joinPicture:(i+1)*joinPicture], want[src+joinPicture:src+2*joinPicture])
			if d > before || d > after {
				wrong++
				wrongAt = append(wrongAt, fmt.Sprintf("%.1f", float64(first+i)/joinFilmFPS))
			}
		}
		at := float64(first+i) / joinFilmFPS
		if joinLineAt(at) != joinLineAt(at-0.1) || joinLineAt(at) != joinLineAt(at+0.1) {
			continue // the line comes or goes with this frame
		}
		b := (first + i) * joinBand
		line := diff(gotBand[i*joinBand:(i+1)*joinBand], wantBand[b:b+joinBand])
		if joinLineAt(at) {
			if line < shownMin {
				shownMin = line
			}
		} else {
			goneMax = max(goneMax, line)
		}
	}
	t.Logf("%s: %d of %d frames, worst difference %.1f, %d nearer to a neighbour %v; line shown: at least %.1f, not shown: at most %.1f",
		filepath.Base(path), frames, rest, worst, wrong, wrongAt[:min(len(wrongAt), 12)], shownMin, goneMax)
	if frames != rest {
		t.Errorf("%d frames, want %d", frames, rest)
	}
	if wrong > 0 {
		t.Errorf("%d frames are not the film's frame for their time", wrong)
	}
	if lines && shownMin < 2*goneMax {
		t.Errorf("a line is missing or stands where there is none")
	}
	times := e.joinTimes(t, path, "v")
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, v := range times {
		lo, hi = min(lo, v), max(hi, v)
	}
	if span := hi - lo; math.Abs(span-float64(rest-1)/joinFilmFPS) > 0.02 {
		t.Errorf("the picture spans %.3f s, want %.3f", span, float64(rest-1)/joinFilmFPS)
	}
}

// checkJoinSound looks for silence, jumps of the clock and the right length.
func (e *realEnv) checkJoinSound(t *testing.T, path string, seconds float64) {
	t.Helper()
	raw := e.joinRaw(t, path, "-map", "0:a", "-ac", "1", "-ar", "8000", "-f", "s16le")
	quiet := 0
	var at []string
	for i := 800; i+160 <= len(raw)/2-800; i += 80 { // 10 ms steps, 20 ms windows
		sum := 0.0
		for j := i; j < i+160; j++ {
			v := float64(int16(binary.LittleEndian.Uint16(raw[2*j:])))
			sum += v * v
		}
		if math.Sqrt(sum/160) < 500 {
			quiet++
			at = append(at, fmt.Sprintf("%.2f", float64(i)/8000))
		}
	}
	times := e.joinTimes(t, path, "a")
	gap, back := 0.0, 0.0
	for i := 1; i < len(times); i++ {
		gap, back = max(gap, times[i]-times[i-1]), min(back, times[i]-times[i-1])
	}
	t.Logf("%s: %.3f s of sound, %d quiet windows %v, longest step %.4f, back %.4f", filepath.Base(path), float64(len(raw))/16000, quiet, at[:min(len(at), 12)], gap, back)
	if quiet > 0 {
		t.Errorf("the sound is interrupted at %v", at[:min(len(at), 12)])
	}
	if got := float64(len(raw)) / 16000; math.Abs(got-seconds) > 0.15 {
		t.Errorf("%.3f s of sound, want %.3f", got, seconds)
	}
	if gap > 0.06 || back < -0.001 {
		t.Errorf("the sound's clock jumps: longest step %.4f, back %.4f", gap, back)
	}
}

// Burned-in subtitles come from a script per stretch of the film, so a film is
// encoded in several runs. Nobody may see or hear where they join.
//
// ETHER_BURN_JOINS_CARD=1 runs it on this machine's graphics card and fails if
// the card doesn't encode. ffmpeg and ffprobe come from PATH.
func TestIntegrationBurnedSubtitlesAcrossJoins(t *testing.T) {
	card := os.Getenv("ETHER_BURN_JOINS_CARD") != ""
	opts := []Option{WithSegmentTimeout(5 * time.Minute)}
	if !card {
		opts = append(opts, WithoutHWDetection())
	}
	e := newRealEnv(t, opts...)
	if card {
		hw := e.m.hardware().hw
		t.Logf("card: %s %s, encoders %v", hw.Name, hw.Device, hw.Encoders)
		if hw.Name == "" || hw.Name == AccelNone {
			t.Fatal("no graphics card found")
		}
	}
	if !e.m.hardware().feat.hasFilter("subtitles") {
		t.Skip("installed FFmpeg lacks the libass subtitles filter")
	}
	info := genJoinFilm(t, e)
	source := filepath.Join(e.dir, "joins.mkv")
	probe, _ := mediaproc.CommandContext(t.Context(), 2*time.Minute, e.ffmpeg, "-hide_banner", "-v", "verbose", "-i", source, "-filter_complex",
		"[0:0]subtitles=filename="+escapeFilterValue(source)+":si=1[v]", "-map", "[v]", "-frames:v", "20", "-f", "null", "-").CombinedOutput()
	if strings.Contains(string(probe), "failed to find any fallback") {
		t.Skip("libass finds no font on this host")
	}
	request := func(name, container string, audio, subtitle int, start time.Duration) core.HLSRequest {
		return core.HLSRequest{SessionID: "join-" + name, ReleaseID: "joins", InputURL: e.url("joins.mkv"), Info: *info, StartOffset: start,
			Decision: core.Decision{Kind: core.DecisionTranscode, Container: container, VideoCodec: "h264", AudioCodec: "aac", BitrateKbps: 1500,
				AudioStream: audio, SubtitleStream: subtitle, BurnSubtitles: true}}
	}
	hevc := func(req core.HLSRequest) core.HLSRequest {
		req.Decision.VideoCodec = "hevc"
		return req
	}
	adaptive := func(req core.HLSRequest) core.HLSRequest { // as Vela asks for it
		req.LazyStart, req.Continuous, req.AdaptiveHLS = true, true, true
		return req
	}
	copied := func(req core.HLSRequest) core.HLSRequest {
		req.Decision.AudioCopy, req.Decision.AudioCodec = true, "ac3"
		return req
	}
	runs := func(t *testing.T, s *Session, atLeast int) {
		t.Helper()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.runSeq < atLeast {
			t.Errorf("%d runs, want at least %d: the joins were not tried", s.runSeq, atLeast)
		}
		if card && (s.cur == nil || !s.cur.hw) {
			t.Error("the last run was not on the card")
		}
	}
	for _, c := range []struct {
		name, container string
		audio, subtitle int
		start           time.Duration
		runs            int
		copySound       bool
		hevc            bool
		adaptive        bool
	}{
		{"ts-ass", ContainerMPEGTS, 1, 4, 0, 3, false, false, false},
		{"fmp4-srt-second-sound", ContainerFMP4, 2, 3, 0, 3, false, false, false},
		{"ts-from-the-first-join", ContainerMPEGTS, 1, 4, time.Minute, 2, false, false, false},
		{"ts-copied-sound", ContainerMPEGTS, 2, 4, 0, 3, true, false, false},
		{"fmp4-copied-sound", ContainerFMP4, 2, 3, 0, 3, true, false, false},
		{"fmp4-hevc", ContainerFMP4, 1, 4, 0, 3, false, true, false},
		{"fmp4-hevc-copied-sound", ContainerFMP4, 2, 4, 0, 3, true, true, false},
		{"ts-hevc", ContainerMPEGTS, 1, 4, 0, 3, false, true, false},
		{"fmp4-adaptive", ContainerFMP4, 1, 4, 0, 3, false, false, true},
		{"fmp4-adaptive-hevc", ContainerFMP4, 2, 4, 0, 3, false, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := request(c.name, c.container, c.audio, c.subtitle, c.start)
			if c.copySound {
				req = copied(req)
			}
			if c.hevc {
				req = hevc(req)
			}
			if c.adaptive {
				req = adaptive(req)
			}
			hs, err := e.m.StartHLS(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			defer hs.Close()
			s := hs.(*Session)
			var all []byte
			if c.container == ContainerFMP4 {
				all = fetch(t, hs, InitSegment)
			}
			for n := 0; n < s.total; n++ {
				all = append(all, fetch(t, hs, n)...)
			}
			runs(t, s, c.runs)
			path := e.writeTemp(t, c.name+map[string]string{ContainerFMP4: ".mp4", ContainerMPEGTS: ".ts"}[c.container], all)
			e.checkJoinPicture(t, path, source, c.start.Seconds(), true)
			seconds := joinFilmSeconds - c.start.Seconds()
			if c.start > 0 {
				// After a resume the sound begins a little before the picture.
				// The same film in one run, as an own file, says how much.
				req.SessionID, req.ReleaseID = "whole-"+c.name, core.LocalCatalogueSourcePrefix+"joins"
				one, err := e.m.StartHLS(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				defer one.Close()
				var whole []byte
				for n := 0; n < one.(*Session).total; n++ {
					whole = append(whole, fetch(t, one, n)...)
				}
				if runs := one.(*Session).runSeq; runs != 1 {
					t.Fatalf("the film without joins took %d runs", runs)
				}
				reference := e.writeTemp(t, "whole-"+c.name+".ts", whole)
				seconds = float64(len(e.joinRaw(t, reference, "-map", "0:a", "-ac", "1", "-ar", "8000", "-f", "s16le"))) / 16000
				t.Logf("one run without joins: %.3f s of sound", seconds)
			}
			e.checkJoinSound(t, path, seconds)
		})
	}
	for _, codec := range []string{"h264", "hevc"} {
		t.Run("dash-"+codec, func(t *testing.T) {
			req := request("dash-"+codec, ContainerFMP4, 2, 4, 0)
			req.Decision.VideoCodec = codec
			s := startDASH(t, e.m, req)
			defer s.Close()
			for rep, kind := range []string{"video", "audio"} {
				all := dashGet(t, s, rep, InitSegment)
				for n := 0; n < s.(*Session).total; n++ {
					all = append(all, dashGet(t, s, rep, n)...)
				}
				path := e.writeTemp(t, "dash-"+codec+"-"+kind+".mp4", all)
				if kind == "video" {
					e.checkJoinPicture(t, path, source, 0, true)
					runs(t, s.(*Session), 3)
				} else {
					e.checkJoinSound(t, path, joinFilmSeconds)
				}
			}
		})
	}
	t.Run("jump onto a join and back", func(t *testing.T) {
		hs, err := e.m.StartHLS(t.Context(), request("jump", ContainerMPEGTS, 1, 4, 0))
		if err != nil {
			t.Fatal(err)
		}
		defer hs.Close()
		s := hs.(*Session)
		fetch(t, hs, 0)
		for _, at := range []int{360, 60, 200} {
			n := at / int(s.segDur/time.Second)
			all := append(fetch(t, hs, n), fetch(t, hs, n+1)...)
			path := e.writeTemp(t, fmt.Sprintf("jump-%d.ts", at), all)
			e.checkJoinPart(t, path, source, float64(at))
		}
	})
}

// checkJoinPart is the line check for a few segments out of the film.
func (e *realEnv) checkJoinPart(t *testing.T, path, source string, start float64) {
	t.Helper()
	band := []string{"-map", "0:v", "-fps_mode", "passthrough", "-vf", "crop=320:60:0:120,scale=80:15,format=gray", "-f", "rawvideo"}
	got, want := e.joinRaw(t, path, band...), e.joinRaw(t, source, band...)
	shown, gone := math.Inf(1), 0.0
	for i := 0; i < len(got)/joinBand; i++ {
		at := start + float64(i)/joinFilmFPS
		if joinLineAt(at) != joinLineAt(at-0.1) || joinLineAt(at) != joinLineAt(at+0.1) {
			continue
		}
		sum, b := 0, (int(math.Round(start*joinFilmFPS))+i)*joinBand
		for j := range joinBand {
			d := int(got[i*joinBand+j]) - int(want[b+j])
			sum += max(d, -d)
		}
		if d := float64(sum) / joinBand; joinLineAt(at) {
			shown = min(shown, d)
		} else {
			gone = max(gone, d)
		}
	}
	t.Logf("%s: %d frames; line shown: at least %.1f, not shown: at most %.1f", filepath.Base(path), len(got)/joinBand, shown, gone)
	if len(got)/joinBand < 7*joinFilmFPS || shown < 2*gone {
		t.Errorf("jump to %.0f s: %d frames, shown %.1f, gone %.1f", start, len(got)/joinBand, shown, gone)
	}
}

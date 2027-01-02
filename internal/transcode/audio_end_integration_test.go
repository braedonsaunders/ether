package transcode

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// shortSound makes a film whose sound ends early.
func (e *realEnv) shortSound(t *testing.T, codec string, channels int, film, sound float64) core.MediaInfo {
	t.Helper()
	name := fmt.Sprintf("%s-%.0f.mkv", codec, film)
	e.runGen(t, name, []string{"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=12:duration=%.1f", film),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%.1f", sound),
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-c:a", codec, "-ac", strconv.Itoa(channels), "-max_interleave_delta", "0", filepath.Join(e.dir, name)})
	info, err := e.m.Probe(t.Context(), e.url(name))
	if err != nil {
		t.Fatal(err)
	}
	info.Keyframes = e.keyframeIndex(t, name)
	return *info
}

// soundSpan is where the sound of a segment begins and ends.
func (e *realEnv) soundSpan(t *testing.T, seg []byte) (float64, float64) {
	t.Helper()
	path := e.writeTemp(t, "sound.mp4", seg)
	out, err := mediaproc.CommandContext(t.Context(), time.Minute, e.ffprobe, "-v", "error", "-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	from, to := math.Inf(1), math.Inf(-1)
	for line := range strings.Lines(string(out)) {
		at, length, _ := strings.Cut(strings.Trim(strings.TrimSpace(line), ","), ",")
		start, err1 := strconv.ParseFloat(at, 64)
		dur, err2 := strconv.ParseFloat(length, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		from, to = min(from, start), max(to, start+dur)
	}
	return from, to
}

// A DASH player fetches the sound on its own, so it needs every sound segment
// the manifest lists, also where the film goes on without any.
func TestIntegrationDASHSoundEndsBeforeThePicture(t *testing.T) {
	for _, sound := range []struct {
		codec    string
		channels int
	}{{"eac3", 6}, {"aac", 2}} {
		for _, film := range []struct {
			name          string
			length, sound float64
			from          []float64
		}{
			// Only the end of the run tells that the sound is over.
			{"half", 90, 47.3, []float64{0, 40, 70}},
			// The missing sound shows while the run still goes on.
			{"credits", 300, 273.3, []float64{262, 290}},
		} {
			t.Run(sound.codec+"-"+film.name, func(t *testing.T) {
				t.Parallel()
				e := newRealEnv(t, WithoutHWDetection())
				info := e.shortSound(t, sound.codec, sound.channels, film.length, film.sound)
				for _, video := range []string{"copy", "encode"} {
					for _, from := range film.from {
						t.Run(fmt.Sprintf("%s-from-%.0f", video, from), func(t *testing.T) {
							d := core.Decision{Kind: core.DecisionRemux, Container: ContainerFMP4, VideoCopy: true, AudioCopy: true, AudioStream: 1}
							if video == "encode" {
								d.Kind, d.VideoCopy, d.VideoCodec, d.MaxHeight, d.BitrateKbps = core.DecisionTranscode, false, "h264", 180, 300
							}
							ds := startDASH(t, e.m, core.HLSRequest{SessionID: fmt.Sprintf("%s-%.0f", video, from),
								InputURL: e.url(fmt.Sprintf("%s-%.0f.mkv", sound.codec, film.length)), Info: info, Decision: d})
							t.Cleanup(func() { ds.Close() })
							e.checkSoundThrough(t, ds, from, film.length)
						})
					}
				}
			})
		}
	}
}

// checkSoundThrough fetches picture and sound from a place to the end. The sound has to
// go on from segment to segment without a hole.
func (e *realEnv) checkSoundThrough(t *testing.T, ds core.DASHSession, from, length float64) {
	t.Helper()
	s := ds.(*Session)
	dashGet(t, ds, 0, 0)
	heard := -1.0
	for n := range s.total {
		at := s.segStart(n).Seconds()
		if at < from {
			continue
		}
		dashGet(t, ds, 0, n)
		start, end := e.soundSpan(t, dashGet(t, ds, 1, n))
		if heard >= 0 && start-heard > 0.12 {
			t.Errorf("sound segment %d (%.1f s) begins at %.3f, the one before ended at %.3f", n, at, start, heard)
		}
		if next := min(s.segStart(n+1).Seconds(), length); n < s.total-1 && end < next-0.12 {
			t.Errorf("sound segment %d ends at %.3f, the next one begins at %.3f", n, end, next)
		}
		heard = end
	}
	if heard < length-2 {
		t.Errorf("the sound ends at %.3f, the picture at %.0f", heard, length)
	}
}

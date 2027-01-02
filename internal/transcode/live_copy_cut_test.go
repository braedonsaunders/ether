package transcode

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const liveCutFilm = 15 * time.Minute

// No segment of a copied channel outlasts the target while keyframes come
// often enough, however long it runs. With keyframes every 1.92 seconds one
// was passed over from the tenth minute on, and from the first segment after a
// change of input.
func TestLiveCopyKeepsTheTarget(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	for _, gop := range []struct {
		name, rate string
		frames     int
	}{
		{"1.92 s", "25", 48}, {"1.935 s", "30000/1001", 58}, {"2 s", "25", 50}, {"0.96 s", "50", 48}, {"1 s", "25", 25},
	} {
		t.Run(gop.name, func(t *testing.T) {
			t.Parallel()
			src := filepath.Join(t.TempDir(), "film.ts")
			g := strconv.Itoa(gop.frames)
			if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=size=32x32:rate="+gop.rate+":duration="+secs(liveCutFilm),
				"-c:v", "libx264", "-preset", "ultrafast", "-g", g, "-keyint_min", g, "-sc_threshold", "0", "-f", "mpegts", src).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			for _, run := range []struct {
				name           string
				opening, parts bool
				container      string
			}{
				{"first producer", true, false, ContainerMPEGTS},
				{"later producer", false, false, ContainerMPEGTS},
				{"later producer fMP4", false, false, ContainerFMP4},
				{"written in parts", false, true, ContainerFMP4},
			} {
				for _, target := range []time.Duration{2 * time.Second, 4 * time.Second} {
					t.Run(run.name+" "+target.String(), func(t *testing.T) {
						info := core.MediaInfo{Container: "mpegts", Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 32, Height: 32}}}
						s := baseSpec(info, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioStream: -1, Container: run.container})
						s.Input, s.Dir, s.Start, s.StartSeg, s.SegDur = src, t.TempDir(), 0, 0, target
						s.LiveInput, s.LiveKeyframeOpening, s.RelayCopyChunks = true, run.opening, run.parts
						cmd := exec.Command(ffmpeg, buildArgs(s)...)
						cmd.Dir = s.Dir
						if out, err := cmd.CombinedOutput(); err != nil {
							t.Fatalf("%v: %s", err, out)
						}
						lengths := cutLengths(t, ffprobe, s)
						if len(lengths) < int(liveCutFilm/target)-1 {
							t.Fatalf("%d segments", len(lengths))
						}
						if longest := slices.Max(lengths); longest > target.Seconds()+0.05 {
							t.Errorf("segment %d lasts %.2f s", slices.Index(lengths, longest), longest)
						}
					})
				}
			}
		})
	}
}

// cutLengths is the distance between the first pictures of a run's segments.
func cutLengths(t *testing.T, ffprobe string, s runSpec) []float64 {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(s.Dir, "[0-9]*."+segmentExt(s.Decision.Container)))
	slices.Sort(files)
	var all []byte
	if init, err := os.ReadFile(filepath.Join(s.Dir, s.InitName)); err == nil {
		all = init
	}
	starts := make([]int, len(files))
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		starts[i] = len(all)
		all = append(all, b...)
	}
	path := filepath.Join(t.TempDir(), "all")
	if err := os.WriteFile(path, all, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=dts_time,pos", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var lengths []float64
	first, next := -1.0, 0
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSpace(line), ",")
		at, err1 := strconv.ParseFloat(f[0], 64)
		pos, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil || next == len(starts) || pos < starts[next] {
			continue
		}
		if first >= 0 {
			lengths = append(lengths, at-first)
		}
		first, next = at, next+1
	}
	return lengths
}

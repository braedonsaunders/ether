package transcode

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/testutil/pgssub"
)

func TestBurnedPictureSubtitleReadsFromEarlierOnlyWhenNeeded(t *testing.T) {
	info := mustParse(t, "mkv_pgs.json")
	for at := time.Duration(0); at < 300*time.Second; at += 4 * time.Second {
		info.Keyframes = append(info.Keyframes, core.KeyframePoint{Time: at})
	}
	info.KeyframesSource = core.KeyframeIndexMKVCues
	burned := core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", MaxHeight: 1080, BitrateKbps: 4000, AudioStream: 1, SubtitleStream: 2, BurnSubtitles: true}
	spec := func() runSpec {
		s := baseSpec(info, burned)
		s.Protocol, s.Features.inputBSF = core.ProtocolHLS, true
		return s
	}
	mustContain(t, buildArgs(spec()), "-ss 192.000 -bsf:0 noise=amount=0:drop='lt(pts*tb,", "trim=start=200.000")

	// Saved with the other facts about this FFmpeg, or a restart forgets it.
	if !saveHardwareFeatures(features{inputBSF: true}).restore().inputBSF {
		t.Error("the input filter is not kept over a restart")
	}

	unchanged := map[string]func(*runSpec){
		"from the start":           func(s *runSpec) { s.Start, s.StartSeg = 0, 0 },
		"an older ffmpeg":          func(s *runSpec) { s.Features.inputBSF = false },
		"no keyframe index":        func(s *runSpec) { s.Info.Keyframes = nil },
		"no subtitle in the video": func(s *runSpec) { s.Decision.BurnSubtitles, s.Decision.SubtitleStream = false, 0 },
		"the picture is copied": func(s *runSpec) {
			s.Decision.VideoCodec, s.Decision.MaxHeight, s.Decision.BitrateKbps, s.Decision.VideoCopy = "", 0, 0, true
		},
	}
	for name, change := range unchanged {
		s := spec()
		change(&s)
		if args := joined(buildArgs(s)); strings.Contains(args, "-ss 192.000") {
			t.Errorf("%s: %s", name, args)
		}
	}
}

// A Matroska run counts from its own start, not the title's: the subtitle
// track, the picture and both kinds of audio must still begin together. A
// transport stream has no keyframe index and takes its own way to the same.
func TestBurnedPictureSubtitleShowsInARunStartedInsideIt(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	ctx := t.Context()
	run := func(name string, args ...string) (string, []byte) {
		t.Helper()
		var out, log bytes.Buffer
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout, cmd.Stderr = &out, &log
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s %v: %v %s", name, args, err, log.String())
		}
		return log.String(), out.Bytes()
	}
	dir := t.TempDir()
	sup, media := filepath.Join(dir, "bars.sup"), filepath.Join(dir, "media.mkv")
	// The event at 0 holds the track in place: FFmpeg moves an input to start
	// at its first packet.
	if err := os.WriteFile(sup, pgssub.Bars([2]int{0, 1}, [2]int{7, 14}), 0o600); err != nil {
		t.Fatal(err)
	}
	// Silent but for one second, 13 to 14.
	run(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=black:size=640x360:rate=24", "-f", "lavfi", "-i", "aevalsrc='0.5*sin(6283*t)*between(t,13,14)':s=48000",
		"-i", sup, "-map", "0", "-map", "1", "-map", "2", "-t", "24", "-c:v", "libx264", "-preset", "ultrafast", "-g", "96", "-c:a", "aac", "-c:s", "copy", media)
	// The same film as a broadcast carries it.
	broadcast := filepath.Join(dir, "media.ts")
	run(ffmpeg, "-v", "error", "-fix_sub_duration", "-i", media, "-map", "0", "-c:v", "copy", "-c:a", "copy", "-c:s", "dvbsub", broadcast)
	probe := func(file string) core.MediaInfo {
		t.Helper()
		_, probed := run(ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", file)
		info, err := ParseProbe(probed)
		if err != nil {
			t.Fatal(err)
		}
		return *info
	}
	indexed := probe(media)
	for at := time.Duration(0); at < 24*time.Second; at += 4 * time.Second {
		indexed.Keyframes = append(indexed.Keyframes, core.KeyframePoint{Time: at})
	}
	indexed.KeyframesSource = core.KeyframeIndexMKVCues
	unindexed := probe(broadcast)
	have, err := probeFeatures(ctx, ExecRunner{}, ffmpeg, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !have.inputBSF {
		t.Skip("this ffmpeg cannot filter an input's packets")
	}
	for _, c := range []struct {
		name, file, container string
		info                  core.MediaInfo
		copied                bool
	}{
		{"matroska, copied audio", media, ContainerMatroska, indexed, true},
		{"matroska, encoded audio", media, ContainerMatroska, indexed, false},
		{"transport stream", broadcast, ContainerMPEGTS, unindexed, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := baseSpec(c.info, core.Decision{Kind: core.DecisionTranscode, Container: c.container, VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 360, BitrateKbps: 1000,
				AudioStream: 1, AudioCopy: c.copied, SubtitleStream: 2, BurnSubtitles: true})
			s.Input, s.Dir, s.Protocol, s.Features = c.file, t.TempDir(), core.ProtocolHLS, have
			s.Start, s.StartSeg = 12*time.Second, 3
			if s.titleClock() == (c.container == ContainerMatroska) {
				t.Fatal("meant to test the other clock")
			}
			args := buildArgs(s)
			cmd := exec.CommandContext(ctx, ffmpeg, args...)
			cmd.Dir = s.Dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s\n%s", err, out, joined(args))
			}
			// A Matroska run writes one header and, beside it, segments
			// without one.
			patterns, stream := []string{"0*.ts"}, filepath.Join(s.Dir, "whole.ts")
			if c.container == ContainerMatroska {
				patterns, stream = []string{s.InitName, "0*.mkv"}, filepath.Join(s.Dir, "whole.mkv")
			}
			var whole []byte
			for _, pattern := range patterns {
				names, err := filepath.Glob(filepath.Join(s.Dir, pattern))
				if err != nil || len(names) == 0 {
					entries, _ := os.ReadDir(s.Dir)
					t.Fatalf("no %s: %v %v", pattern, err, entries)
				}
				for _, name := range names {
					part, err := os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					whole = append(whole, part...)
				}
			}
			if err := os.WriteFile(stream, whole, 0o600); err != nil {
				t.Fatal(err)
			}
			log, picture := run(ffmpeg, "-hide_banner", "-copyts", "-i", stream, "-an", "-vf", "showinfo,format=gray", "-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
			var first float64
			if _, rest, ok := strings.Cut(log, "pts_time:"); ok {
				first, _ = strconv.ParseFloat(strings.Fields(rest)[0], 64)
			}
			const size = 640 * 360
			frames := len(picture) / size
			if frames < 11*24 {
				t.Fatalf("%d frames", frames)
			}
			for n := range frames {
				white := 0
				for _, level := range picture[n*size : (n+1)*size] {
					if level > 180 {
						white++
					}
				}
				// The run starts at 12; the event ends at 14.
				if at, shown := float64(n)/24, white > size/200; at < 1.9 && !shown || at > 2.1 && shown {
					t.Fatalf("%.2fs into the run: subtitle shown is %v", at, shown)
				}
			}
			log, _ = run(ffmpeg, "-hide_banner", "-copyts", "-i", stream, "-vn", "-af", "silencedetect=noise=-30dB:duration=0.2", "-f", "null", "-")
			// The sound at 13 comes one second into the run.
			_, rest, ok := strings.Cut(log, "silence_end: ")
			if !ok {
				t.Fatalf("no sound: %s", log)
			}
			sound, _ := strconv.ParseFloat(strings.Fields(rest)[0], 64)
			if off := sound - first - 1; off < -0.15 || off > 0.15 {
				t.Fatalf("the sound is %.3fs from the picture", off)
			}
		})
	}
}

func TestForAnotherNodeSendsKeyframeTimesForABurnedPictureSubtitle(t *testing.T) {
	// Three hours with a keyframe every second or so.
	film := func() core.HLSRequest {
		info := mustParse(t, "mkv_pgs.json")
		origin := 83 * time.Millisecond
		info.FormatStartTime, info.KeyframesSource = &origin, core.KeyframeIndexMKVCues
		for at := origin; at < 3*time.Hour; at += 1001 * time.Millisecond {
			info.Keyframes = append(info.Keyframes, core.KeyframePoint{Time: at, Offset: int64(at / 1000)})
		}
		return core.HLSRequest{Info: info, Decision: core.Decision{Kind: core.DecisionTranscode, Container: ContainerMPEGTS, VideoCodec: "h264", AudioStream: 1, SubtitleStream: 2, BurnSubtitles: true}}
	}
	sent := ForAnotherNode(film())
	if sent.Info.Keyframes != nil || sent.Info.KeyframeTimes == nil {
		t.Fatalf("index %d points, times %d bytes", len(sent.Info.Keyframes), len(sent.Info.KeyframeTimes))
	}
	if wire, err := json.Marshal(sent.Info.KeyframeTimes); err != nil || len(wire) > 25<<10 {
		t.Fatalf("%d bytes on the wire: %v", len(wire), err)
	}
	if !distributedRequestSize(sent) {
		t.Fatal("too long for one message")
	}
	// What the other server reads is the index's answer, a step early at most.
	there := sent.Info
	there.KeyframesSource = ""
	for _, at := range []time.Duration{50 * time.Millisecond, time.Second, 12 * time.Second, time.Hour, 3*time.Hour - time.Second, 4 * time.Hour} {
		want, wantOK := indexedKeyframeBefore(film().Info, at)
		got, ok := indexedKeyframeBefore(there, at)
		if ok != wantOK || got > want || want-got >= keyframeTimeStep {
			t.Errorf("at %v: %v %v, the index says %v %v", at, got, ok, want, wantOK)
		}
	}
	// A request read back from the store has the times and no index.
	again := sent
	again.Info = there
	if got := ForAnotherNode(again).Info.KeyframeTimes; !bytes.Equal(got, sent.Info.KeyframeTimes) {
		t.Errorf("sent on: %d bytes", len(got))
	}

	none := map[string]func(*core.HLSRequest){
		"an index nobody verified": func(r *core.HLSRequest) { r.Info.KeyframesSource = "" },
		"no subtitle burned in":    func(r *core.HLSRequest) { r.Decision.BurnSubtitles, r.Decision.SubtitleStream = false, -1 },
		"a text track":             func(r *core.HLSRequest) { r.Decision.SubtitleStream = 5 },
		"a transport stream":       func(r *core.HLSRequest) { r.Info.Container = "mpegts" },
		"too many to send": func(r *core.HLSRequest) {
			r.Info.Keyframes = nil
			for at := time.Duration(0); at < 3*time.Hour; at += 100 * time.Millisecond {
				r.Info.Keyframes = append(r.Info.Keyframes, core.KeyframePoint{Time: at})
			}
		},
	}
	for name, change := range none {
		r := film()
		change(&r)
		if got := ForAnotherNode(r); got.Info.KeyframeTimes != nil || !distributedRequestSize(got) {
			t.Errorf("%s: %d bytes sent", name, len(got.Info.KeyframeTimes))
		}
	}
}

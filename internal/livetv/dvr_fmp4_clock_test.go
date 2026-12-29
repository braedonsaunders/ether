package livetv

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

// Exercise the real tune route that could have returned the provider's init
// and fMP4 pieces directly. A fresh tune brings a fresh source clock.
func TestDVRProviderFMP4UsesTransportStream(t *testing.T) {
	if testing.Short() {
		t.Skip("opens a real FFmpeg relay")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	colors := []string{"red", "green"}
	for n, offset := range []string{"100", "5"} {
		prefix := fmt.Sprintf("run-%d", n)
		folder := filepath.Join(dir, prefix)
		if err := os.Mkdir(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		// Let FFmpeg write relative playlist URIs, regardless of the
		// host's path separator. Its init file belongs beside the list.
		cmd := mediaproc.CommandContext(t.Context(), time.Minute, ffmpeg, "-v", "error",
			"-f", "lavfi", "-i", "color=c="+colors[n]+":s=160x90:r=12",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "10", "-c:v", "libx264",
			"-threads", "1", "-preset", "ultrafast", "-g", "24", "-c:a", "aac", "-output_ts_offset", offset,
			"-f", "hls", "-hls_segment_type", "fmp4", "-hls_time", "2", "-hls_list_size", "0", "-hls_flags", "independent_segments+omit_endlist",
			"-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "piece-%02d.m4s", "live.m3u8")
		cmd.Dir = folder
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate fMP4 fixture: %v\n%s", err, output)
		}
		for _, name := range []string{"init.mp4", "piece-00.m4s"} {
			if _, err := os.Stat(filepath.Join(folder, name)); err != nil {
				t.Fatalf("fMP4 fixture is missing %s beside the playlist: %v", name, err)
			}
		}
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serveFixtureFile(w, req, filepath.Join(dir, req.URL.Path))
	}))
	t.Cleanup(up.Close)
	s := testService(t, Options{HTTPClient: up.Client(), Transcoder: oneEncoder(t)})
	recorder := &dvrRecorder{d: &dvrRuntime{s: s}}
	viewer := &core.User{ID: 1, IsOwner: true}
	ctx := context.WithValue(t.Context(), dvrTuneKey{}, true)
	var joined []byte
	var firstDuration, total time.Duration
	var clock *dvr.CaptureTSClock
	for n := range colors {
		c, err := s.SaveChannel(ctx, Channel{Name: fmt.Sprintf("Recorder fixture %d", n), Number: strconv.Itoa(n + 1), Kind: "iptv",
			Enabled: true, Screens: &ChannelScreens{NoSignal: "error"}, StreamURL: fmt.Sprintf("%s/run-%d/live.m3u8", up.URL, n)})
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("dvr-fmp4-%d", n)
		caps := dvrCaps
		caps.ClientID = id
		tuned, err := s.tuneWithSession(ctx, viewer, c.ID, caps, id)
		if err != nil {
			t.Fatal(err)
		}
		variant := ""
		// More than one piece gives the demuxer ordinary keyframes behind
		// the join, as it would find in a recording of either source.
		deadline := time.Now().Add(12 * time.Second)
		for {
			playlist, err := recorder.playlist(ctx, viewer, tuned.ID, &variant)
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("tuned playlist: %+v, %v", playlist, err)
			}
			if len(playlist.segments) < 2 {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			for i, segment := range playlist.segments[:2] {
				if segment.init != "" || segment.ext != ".ts" {
					t.Fatalf("recorder got a provider format: %+v", segment)
				}
				piece, err := recorder.segment(ctx, viewer, tuned.ID, segment)
				if err != nil || !isTS(piece) {
					t.Fatalf("recorder did not get MPEG-TS: %d bytes, %v", len(piece), err)
				}
				total += segment.duration
				piece, clock = dvrTransportPiece(piece, segment.duration, clock, i == 0)
				if clock == nil {
					t.Fatal("no clock in relayed TS")
				}
				joined = append(joined, piece...)
			}
			break
		}
		if err := s.Stop(ctx, tuned.ID, viewer); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			firstDuration = total
		}
	}
	path := filepath.Join(dir, "recorded.ts")
	if err := os.WriteFile(path, joined, 0o600); err != nil {
		t.Fatal(err)
	}
	read := runDVRClockTool(t, ffprobe, "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(read)), 64)
	if err != nil || math.Abs(duration-total.Seconds()) > .2 {
		t.Fatalf("recorded TS duration %q, want %s of pictures", read, total)
	}
	seek := strconv.FormatFloat(firstDuration.Seconds()+.5, 'f', 3, 64)
	frame := runDVRClockTool(t, ffmpeg, "-ss", seek, "-i", path, "-map", "0:v:0", "-frames:v", "1",
		"-vf", "scale=1:1", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "pipe:1")
	if len(frame) != 3 || frame[1] < 90 || frame[1] <= frame[0] || frame[1] <= frame[2] {
		t.Fatalf("seek behind the fMP4 source join at %s s got RGB %v, want green", seek, frame)
	}
}

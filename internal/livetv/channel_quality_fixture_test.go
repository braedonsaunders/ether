package livetv

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	channelQualityAurora = "Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv"
	channelQualityHarbor = "Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv"
)

func channelQualityTool(t *testing.T, ctx context.Context, program string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, program, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", program, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Run a native 4K file and the following 1080p programme through Ether's real
// loopback decoder, raw frame transport and continuous HEVC encoder. Both
// transports must preserve the source marker across a known segment boundary.
// This codec fixture holds the working format fixed to test the native-4K
// detector separately from the production planner's format decision.
func TestChannelQualityRealDecoderDelivery(t *testing.T) {
	dir := os.Getenv("ETHER_CHANNEL_QUALITY_FIXTURES")
	if testing.Short() || dir == "" {
		t.Skip("set ETHER_CHANNEL_QUALITY_FIXTURES to the generated media directory")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	manager, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: t.TempDir(), HWAccel: "none"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	f := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	captureDir := t.TempDir()
	encoder, err := manager.StartEncoder(ctx, transcode.EncoderRequest{
		SessionID: "channel-quality-proof", Source: f, SegmentDuration: 4 * time.Second, DVRWindow: time.Minute,
		Decision: core.Decision{Kind: core.DecisionTranscode, VideoCodec: "hevc", AudioCodec: "aac", MaxHeight: 2160, BitrateKbps: 24000, AudioChannels: 2, AudioSampleRate: 48000},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	const openingFrames = 120
	tick := 0
	origin := time.Now()
	for _, programme := range []struct {
		name   string
		frames int
	}{{channelQualityAurora, openingFrames}, {channelQualityHarbor, 150}} {
		func() {
			file := filepath.Join(dir, programme.name)
			if _, err := os.Stat(file); err != nil {
				t.Fatal(err)
			}
			var reads atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/pinned" {
					http.NotFound(w, r)
					return
				}
				reads.Add(1)
				http.ServeFile(w, r, file)
			}))
			defer server.Close()
			decoder, err := manager.StartDecoder(ctx, transcode.DecoderRequest{
				SessionID: fmt.Sprintf("pinned-%d", tick), InputURL: server.URL + "/pinned", Format: f,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer decoder.Close()
			for range programme.frames {
				frame, err := decoder.Next(ctx)
				if err != nil {
					t.Fatalf("%s frame %d: %v", programme.name, tick, err)
				}
				frame.OutputTime = origin.Add(time.Duration(tick) * time.Second / 30)
				err = encoder.Write(ctx, frame)
				frame.ReleaseVideo()
				if err != nil {
					t.Fatalf("encode tick %d: %v", tick, err)
				}
				tick++
			}
			if reads.Load() == 0 {
				t.Fatal("decoder never opened the pinned grant")
			}
		}()
	}
	index := encoder.Segments()
	var before, after transcode.Segment
	var seen bool
	for seq := int64(-1); ; {
		seg, err := index.Wait(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		if seg.Seq != seq+1 || seen && !seg.Start.Equal(before.Start.Add(before.Duration)) {
			t.Fatalf("timeline gap before %+v after %+v", before, seg)
		}
		if !seg.Start.Before(origin.Add(4 * time.Second)) {
			after = seg
			break
		}
		seq, before, seen = seg.Seq, seg, true
	}
	if !seen || !after.Start.Equal(origin.Add(4*time.Second)) {
		t.Fatalf("source boundary before %+v after %+v, want %s", before, after, origin.Add(4*time.Second))
	}

	init := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	index.ServeInit(init, req)
	if init.Code != http.StatusOK || init.Body.Len() == 0 {
		t.Fatalf("init: %d (%d bytes)", init.Code, init.Body.Len())
	}
	script := filepath.Join("..", "..", "scripts", "channel-quality-proof", "fixture.py")
	for _, media := range []struct {
		seg    transcode.Segment
		source string
	}{{before, "native4k"}, {after, "next"}} {
		for _, transport := range []string{"ts", "mp4"} {
			rec := httptest.NewRecorder()
			if transport == "ts" {
				index.ServeTS(rec, req, media.seg.Seq)
			} else {
				index.ServeFMP4(rec, req, media.seg.Seq)
			}
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("%s segment %d: %d (%d bytes)", transport, media.seg.Seq, rec.Code, rec.Body.Len())
			}
			data := rec.Body.Bytes()
			if transport == "mp4" {
				data = append(append([]byte(nil), init.Body.Bytes()...), data...)
			}
			path := filepath.Join(captureDir, fmt.Sprintf("%s.%s", media.source, transport))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{script, "inspect", path, "--expect-source", media.source, "--expect-height", "2160"}
			if media.source == "native4k" {
				args = append(args, "--genuine-4k")
			}
			t.Log(channelQualityTool(t, ctx, python, args...))
			channelQualityTool(t, ctx, ff, "-nostdin", "-v", "error", "-xerror", "-i", path, "-f", "null", "-")
		}
	}
}

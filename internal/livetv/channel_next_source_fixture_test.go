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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type nextSourceFixturePlayback struct {
	fakePlayback
	url    string
	refuse bool
	mu     sync.Mutex
	modes  []bool
}

func (p *nextSourceFixturePlayback) PrepareChannel(_ context.Context, _ *core.User, key core.RatingKey, caps core.ClientCaps, _ string) (*core.PlaySession, error) {
	p.mu.Lock()
	p.modes = append(p.modes, caps.BroadcastPreloadSource)
	p.mu.Unlock()
	role, height := "baseline", 720
	if key != core.MovieKey(1) {
		role = "next"
		if caps.BroadcastPreloadSource {
			if p.refuse {
				return nil, core.ErrNotAvailable
			}
			role, height = "native1080", 1080
		}
	}
	return &core.PlaySession{ID: role, Info: core.MediaInfo{Duration: 24 * time.Second, Streams: []core.StreamInfo{
		{Index: 0, Type: "video", Codec: "h264", Width: height * 16 / 9, Height: height},
		{Index: 1, Type: "audio", Codec: "aac", Channels: 2},
	}}, Resolution: &core.Resolution{Release: core.Release{ID: role}}}, nil
}

func (p *nextSourceFixturePlayback) InputURL(id string) string { return p.url + "/" + id }

// The real programme planner picks the cold and next inputs. Both decoders
// feed one fixed-format encoder. The schedule leads the next programme by
// 96 seconds, while four seconds of actual media are enough to test the cut.
func TestChannelQualityRealNextProgrammeAtFixedHeight(t *testing.T) {
	dir := os.Getenv("ETHER_CHANNEL_NEXT_FIXTURES")
	if testing.Short() || dir == "" {
		t.Skip("set ETHER_CHANNEL_NEXT_FIXTURES to the generated next-programme media directory")
	}
	files := map[string]string{
		"baseline":   "Channel.Quality.Aurora.2026.720p.WEB-DL.H264.mkv",
		"native1080": "Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv",
		"next":       "Channel.Quality.Harbor.2026.720p.WEB-DL.H264.mkv",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := files[r.URL.Path[1:]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dir, name))
	}))
	defer server.Close()
	for _, tc := range []struct {
		marker string
		refuse bool
		modes  []bool
	}{{"native1080", false, []bool{false, true}}, {"next", true, []bool{false, true, false}}} {
		t.Run(tc.marker, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			format := transcode.RawFormat{Width: 1920, Height: 1080, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			enc, err := m.StartEncoder(ctx, transcode.EncoderRequest{Source: format, SegmentDuration: 2 * time.Second,
				Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: 1080, BitrateKbps: 8000}})
			if err != nil {
				t.Fatal(err)
			}
			defer enc.Close()
			origin := time.Now().UTC()
			pb := &nextSourceFixturePlayback{url: server.URL, refuse: tc.refuse}
			s := testService(t, Options{Playback: pb, Now: func() time.Time { return origin }})
			c := testChannel()
			if _, err := s.SaveChannel(ctx, c); err != nil {
				t.Fatal(err)
			}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: format, runner: m, sourceKbps: 3000}
			const duration = 96 * time.Second
			tick := 0
			for i := range 2 {
				start := origin.Add(time.Duration(i) * duration)
				prog := Programme{ID: fmt.Sprintf("item-%d", i), ChannelID: c.ID, Start: start, End: start.Add(duration), Item: c.Items[i]}
				func() {
					began := time.Now()
					dec, release, err := p.programme(prog).open(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					defer dec.Close()
					t.Logf("programme %d first decoded source frame ready after %s", i+1, time.Since(began).Round(time.Millisecond))
					for range 120 + i*30 {
						frame, err := dec.Next(ctx)
						if err != nil {
							t.Fatalf("programme %d frame %d: %v", i+1, tick, err)
						}
						frame.OutputTime = origin.Add(time.Second * time.Duration(tick) / 30)
						err = enc.Write(ctx, frame)
						frame.ReleaseVideo()
						if err != nil {
							t.Fatal(err)
						}
						tick++
					}
				}()
			}
			pb.mu.Lock()
			modes := slices.Clone(pb.modes)
			pb.mu.Unlock()
			if !slices.Equal(modes, tc.modes) {
				t.Fatalf("source preparation modes %v, want %v", modes, tc.modes)
			}
			index := enc.Segments()
			script := filepath.Join("..", "..", "scripts", "channel-quality-proof", "fixture.py")
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			var init *httptest.ResponseRecorder
			captureDir := t.TempDir()
			var after int64 = -1
			for {
				segment, err := index.Wait(ctx, after)
				if err != nil || segment.Seq != after+1 {
					t.Fatalf("output segment after %d: %+v, %v", after, segment, err)
				}
				after = segment.Seq
				atBoundary := segment.Start.Equal(origin.Add(4 * time.Second))
				if segment.Start.After(origin.Add(4 * time.Second)) {
					t.Fatal("missing programme boundary at 4 seconds of output")
				}
				if segment.Start.Add(segment.Duration).Before(origin.Add(4*time.Second)) && !segment.Start.Equal(origin) {
					continue
				}
				if init == nil {
					init = httptest.NewRecorder()
					index.ServeInit(init, req)
				}
				want := "baseline"
				if atBoundary {
					want = tc.marker
				}
				for _, container := range []string{"ts", "mp4"} {
					media := httptest.NewRecorder()
					if container == "ts" {
						index.ServeTS(media, req, segment.Seq)
					} else {
						index.ServeFMP4(media, req, segment.Seq)
					}
					if init.Code != 200 || media.Code != 200 || media.Body.Len() == 0 {
						t.Fatalf("init or media missing for segment %d", segment.Seq)
					}
					blob := media.Body.Bytes()
					if container == "mp4" {
						blob = append(slices.Clone(init.Body.Bytes()), blob...)
					}
					path := filepath.Join(captureDir, fmt.Sprintf("%d.%s", segment.Seq, container))
					if err := os.WriteFile(path, blob, 0600); err != nil {
						t.Fatal(err)
					}
					out, err := exec.CommandContext(ctx, "python3", "-B", script, "inspect", path,
						"--expect-source", want, "--expect-height", "1080").CombinedOutput()
					if err != nil {
						t.Fatalf("%s source marker %s: %v, %s", container, want, err, out)
					}
					t.Logf("%s at %s %s", container, segment.Start.Sub(origin), out)
				}
				if atBoundary {
					break
				}
			}
		})
	}
}

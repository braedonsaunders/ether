package livetv

import (
	"bytes"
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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestChannelUHDUsesBitstreamTransferWithoutContainerTag(t *testing.T) {
	caps := core.ClientCaps{BroadcastBitrateKbps: 6000, BroadcastPreloadSource: true, BroadcastSourceMaxHeight: 2160}
	for name, transfer := range map[string]string{"hevc_hdr10_eac3_ac3_ass.mkv": "smpte2084", "hevc_hlg_dts.mkv": "arib-std-b67"} {
		data, err := os.ReadFile(filepath.Join("..", "transcode", "testdata", "nativeprobe", name))
		if err != nil {
			t.Fatal(err)
		}
		// The video Colour element has only its range (55b9), with no transfer
		// child (55ba). The ordinary native probe reads the HEVC bitstream VUI.
		if !bytes.Contains(data, []byte{0x55, 0xb0, 0x84, 0x55, 0xb9, 0x81, 0x01}) {
			t.Fatalf("%s no longer exercises a container without a transfer tag", name)
		}
		info, err := transcode.ProbeHeader(t.Context(), bytes.NewReader(data), int64(len(data)), transcode.DefaultHeaderProbeBudget)
		if err != nil || info.Video() == nil || info.Video().ColorTransfer != transfer {
			t.Fatalf("%s: expected bitstream transfer %s, media=%+v: %v", name, transfer, info, err)
		}
		if !releasepolicy.ChannelPreloadMediaAllowed(core.Release{}, "Untagged.mkv", *info, caps) {
			t.Fatalf("%s was refused on the qualified HDR conversion path", name)
		}
		sdr := caps
		sdr.BroadcastSourceMaxHeight = 0
		if releasepolicy.ChannelPreloadMediaAllowed(core.Release{}, "Untagged.mkv", *info, sdr) {
			t.Fatalf("%s escaped the SDR-only preload", name)
		}
	}
}

type nextSourceFixturePlayback struct {
	fakePlayback
	url          string
	betterMarker string
	betterHeight int
	facts        map[string]core.MediaInfo
	refuse       bool
	mu           sync.Mutex
	modes        []int
}

func (p *nextSourceFixturePlayback) PrepareChannel(_ context.Context, _ *core.User, key core.RatingKey, caps core.ClientCaps, _ string) (*core.PlaySession, error) {
	p.mu.Lock()
	p.modes = append(p.modes, caps.ChannelPreloadMaxHeight())
	p.mu.Unlock()
	role := "baseline"
	if key != core.MovieKey(1) {
		role = "next"
		if caps.BroadcastPreloadSource {
			if p.refuse || caps.ChannelPreloadMaxHeight() != p.betterHeight {
				return nil, core.ErrNotAvailable
			}
			role = p.betterMarker
		}
	}
	return &core.PlaySession{ID: role, Info: p.facts[role], Resolution: &core.Resolution{Release: core.Release{ID: role}}}, nil
}

func (p *nextSourceFixturePlayback) InputURL(id string) string { return p.url + "/" + id }

// The real programme planner picks the cold and next inputs. Both decoders
// feed one fixed-format encoder. The schedule leads the next programme by
// 96 seconds, while four seconds of actual media are enough to test the cut.
func TestChannelQualityRealNextProgrammeAtFixedHeight(t *testing.T) {
	checkNextSourceFixture(t, "ETHER_CHANNEL_NEXT_FIXTURES", 1080, 8000, "native1080", map[string]string{
		"baseline":   "Channel.Quality.Aurora.2026.720p.WEB-DL.H264.mkv",
		"native1080": "Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv",
		"next":       "Channel.Quality.Harbor.2026.720p.WEB-DL.H264.mkv",
	})
}

func TestChannelQualityRealUHDProgrammeAtFixedHeight(t *testing.T) {
	checkNextSourceFixture(t, "ETHER_CHANNEL_UHD_FIXTURES", 2160, 24000, "native4k", map[string]string{
		"baseline": "Channel.Quality.Aurora.2026.1080p.WEB-DL.H264.mkv",
		"native4k": "Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv",
		"next":     "Channel.Quality.Harbor.2026.1080p.WEB-DL.H264.mkv",
	})
}

func checkNextSourceFixture(t *testing.T, key string, height, bitrate int, better string, files map[string]string) {
	t.Helper()
	dir := os.Getenv(key)
	if testing.Short() || dir == "" {
		t.Skipf("set %s to the generated programme media directory", key)
	}
	facts := make(map[string]core.MediaInfo, len(files))
	for role, name := range files {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		stat, err := f.Stat()
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		info, err := transcode.ProbeHeader(t.Context(), f, stat.Size(), transcode.DefaultHeaderProbeBudget)
		f.Close()
		if err != nil || info == nil || info.Video() == nil {
			t.Fatalf("probe %s: %v", role, err)
		}
		facts[role] = *info
	}
	if v := facts[better].Streams[0]; v.Width != height*16/9 || v.Height != height {
		t.Fatalf("%s native source is %dx%d", better, v.Width, v.Height)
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
		modes  []int
	}{{better, false, []int{0, height}}, {"next", true, []int{0, height, 0}}} {
		t.Run(tc.marker, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			format := transcode.RawFormat{Width: height * 16 / 9, Height: height, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			enc, err := m.StartEncoder(ctx, transcode.EncoderRequest{Source: format, SegmentDuration: 2 * time.Second,
				Decision: core.Decision{VideoCodec: "h264", AudioCodec: "aac", MaxHeight: height, BitrateKbps: bitrate}})
			if err != nil {
				t.Fatal(err)
			}
			defer enc.Close()
			origin := time.Now().UTC()
			pb := &nextSourceFixturePlayback{url: server.URL, betterHeight: height, betterMarker: better, facts: facts, refuse: tc.refuse}
			s := testService(t, Options{Playback: pb, Now: func() time.Time { return origin }})
			c := testChannel()
			if _, err := s.SaveChannel(ctx, c); err != nil {
				t.Fatal(err)
			}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: format, runner: m,
				sourceKbps: 3000, caps: core.ClientCaps{BroadcastSourceMaxHeight: height}}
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
					args := []string{"-B", script, "inspect", path, "--expect-source", want, "--expect-height", strconv.Itoa(height)}
					if want == "native4k" {
						args = append(args, "--genuine-4k")
					}
					out, err := exec.CommandContext(ctx, "python3", args...).CombinedOutput()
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

package livetv

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type uhdOpeningFixturePlayback struct {
	fakePlayback
	url             string
	facts           map[string]core.MediaInfo
	ready           bool
	slow            bool
	only            bool
	ordinaryCleanup chan struct{}
}

func (p *uhdOpeningFixturePlayback) ChannelReadyRelease(_ context.Context, _ *core.User, _ core.RatingKey, caps core.ClientCaps) (string, bool) {
	if p.ready && caps.ChannelPreloadMaxHeight() == 2160 {
		return "native4k", true
	}
	return "", false
}

func (p *uhdOpeningFixturePlayback) PrepareChannel(ctx context.Context, _ *core.User, _ core.RatingKey, caps core.ClientCaps, _ string) (*core.PlaySession, error) {
	role := "baseline"
	pause := time.Duration(0)
	if caps.OpensReadyUHDChannelSource() && caps.BroadcastReadyRelease == "native4k" {
		role = "native4k"
		if p.slow {
			pause = 2 * time.Second
		}
	} else if p.only {
		return nil, core.ErrNotAvailable
	} else if p.ready && !p.slow {
		// A ready 4K decoder wins while the ordinary request is still opening.
		pause = time.Second
	}
	if pause > 0 {
		wait := time.NewTimer(pause)
		defer wait.Stop()
		select {
		case <-wait.C:
		case <-ctx.Done():
			if role == "baseline" && p.ordinaryCleanup != nil {
				time.Sleep(1500 * time.Millisecond)
				close(p.ordinaryCleanup)
			}
			return nil, ctx.Err()
		}
	}
	return &core.PlaySession{ID: role, Info: p.facts[role], Resolution: &core.Resolution{Release: core.Release{ID: role}}}, nil
}

func (p *uhdOpeningFixturePlayback) InputURL(id string) string { return p.url + "/" + id }

func TestChannelQualityRealUHDOpeningSource(t *testing.T) {
	dir := os.Getenv("ETHER_CHANNEL_UHD_FIXTURES")
	if testing.Short() || dir == "" {
		t.Skip("set ETHER_CHANNEL_UHD_FIXTURES to the generated programme media directory")
	}
	files := map[string]string{
		"baseline": "Channel.Quality.Aurora.2026.1080p.WEB-DL.H264.mkv",
		"native4k": "Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv",
	}
	facts := make(map[string]core.MediaInfo, len(files))
	for role, file := range files {
		f, err := os.Open(filepath.Join(dir, file))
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
			t.Fatalf("%s source probe: %v", role, err)
		}
		facts[role] = *info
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
	var ordinaryReady time.Duration
	for _, tc := range []struct {
		name, want                     string
		ready, slow, only, slowCleanup bool
	}{
		{name: "unavailable", want: "baseline"},
		{name: "ready", want: "native4k", ready: true},
		{name: "ready-ordinary-cleanup", want: "native4k", ready: true, slowCleanup: true},
		{name: "only-ready-copy", want: "native4k", ready: true, only: true},
		{name: "late", want: "baseline", ready: true, slow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			m, err := transcode.New(config.Transcode{TempDir: t.TempDir(), HWAccel: "none"}, slog.New(slog.NewTextHandler(io.Discard, nil)), transcode.WithoutHWDetection())
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			format := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
			enc, err := m.StartEncoder(ctx, transcode.EncoderRequest{Source: format, SegmentDuration: 2 * time.Second,
				Decision: core.Decision{VideoCodec: "hevc", AudioCodec: "aac", MaxHeight: 2160, BitrateKbps: uhdKbps}})
			if err != nil {
				t.Fatal(err)
			}
			defer enc.Close()
			origin := time.Now().UTC()
			pb := &uhdOpeningFixturePlayback{url: server.URL, facts: facts, ready: tc.ready, slow: tc.slow, only: tc.only}

			if tc.slowCleanup {
				pb.ordinaryCleanup = make(chan struct{})
				t.Cleanup(func() {
					select {
					case <-pb.ordinaryCleanup:
					case <-time.After(3 * time.Second):
						t.Error("ordinary candidate was not cancelled and drained")
					}
				})
			}
			s := testService(t, Options{Playback: pb, Now: func() time.Time { return origin }})
			c := testChannel()
			if _, err := s.SaveChannel(ctx, c); err != nil {
				t.Fatal(err)
			}
			p := &scheduleBroadcastPlanner{s: s, channel: c, user: core.User{ID: 1, IsOwner: true}, format: format, runner: m, sourceKbps: 3000}
			prog := Programme{ID: "opening", ChannelID: c.ID, Start: origin.Add(-time.Second), End: origin.Add(time.Minute), Item: c.Items[0]}
			began := time.Now()
			dec, release, err := p.programme(prog).open(ctx)
			first := time.Since(began)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			defer dec.Close()
			if first > time.Second {
				t.Fatalf("first source waited for the deliberately slow competing path: %s", first)
			}
			if !tc.ready {
				ordinaryReady = first
			}
			if tc.slow && first > ordinaryReady+100*time.Millisecond {
				t.Fatalf("late UHD source delayed ordinary opening: matched ordinary %s, late UHD %s", ordinaryReady, first)
			}
			t.Logf("opening decoder ready in %s", first.Round(time.Millisecond))
			for tick := range 95 {
				frame, err := dec.Next(ctx)
				if err != nil {
					t.Fatalf("opening frame %d: %v", tick, err)
				}
				frame.OutputTime = origin.Add(time.Second * time.Duration(tick) / 30)
				err = enc.Write(ctx, frame)
				frame.ReleaseVideo()
				if err != nil {
					t.Fatal(err)
				}
			}
			idx := enc.Segments()
			seg, err := idx.Wait(ctx, -1)
			if err != nil || seg.Seq != 0 || !seg.Start.Equal(origin) {
				t.Fatalf("first published segment: %#v (%v)", seg, err)
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			init, media := httptest.NewRecorder(), httptest.NewRecorder()
			idx.ServeInit(init, req)
			idx.ServeFMP4(media, req, seg.Seq)
			if init.Code != 200 || media.Code != 200 {
				t.Fatalf("first publication HTTP init=%d media=%d", init.Code, media.Code)
			}
			path := filepath.Join(t.TempDir(), "opening.mp4")
			if err := os.WriteFile(path, append(init.Body.Bytes(), media.Body.Bytes()...), 0o600); err != nil {
				t.Fatal(err)
			}
			script := os.Getenv("ETHER_CHANNEL_FIXTURE_TOOL")
			if script == "" {
				script = filepath.Join("..", "..", "scripts", "channel-quality-proof", "fixture.py")
			}
			args := []string{"-B", script, "inspect", path, "--expect-source", tc.want, "--expect-height", "2160", "--expect-codec", "hevc"}
			if tc.ready && !tc.slow {
				args = append(args, "--genuine-4k")
			}
			out, err := exec.CommandContext(ctx, "python3", args...).CombinedOutput()
			if err != nil {
				t.Fatalf("opening source: %v (%s)", err, out)
			}
			t.Logf("first published HEVC segment %s", out)
		})
	}
}

package playback

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type pacedChannelFixture struct {
	*os.File
	release string
	size    int64
}

func (s pacedChannelFixture) Size() int64         { return s.size }
func (s pacedChannelFixture) ReleaseID() string   { return s.release }
func (s pacedChannelFixture) LocalFile() *os.File { return s.File }

func (s pacedChannelFixture) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	// Supply real file bytes through the ordinary loopback range path while
	// making the delivery window observable on a fast disk.
	const bytesPerSecond = 10 << 20
	timer := time.NewTimer(time.Duration(int64(len(p)) * int64(time.Second) / bytesPerSecond))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
		return s.ReadAt(p, off)
	}
}

// The exact-source test uses a real FFmpeg probe and decoder, HTTP loopback,
// and fresh bytes from an opened disk file. Replacing the native file with a
// different inode of the same size and mtime must invalidate a passing sample.
func TestChannelQualityRealPinnedSourceRevision(t *testing.T) {
	dir := os.Getenv("ETHER_CHANNEL_QUALITY_FIXTURES")
	if testing.Short() || dir == "" {
		t.Skip("set ETHER_CHANNEL_QUALITY_FIXTURES to the generated 24-second media directory")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	working, err := os.MkdirTemp(dir, "pinned-source-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(working) })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manager, err := transcode.New(config.Transcode{FFmpegPath: ff, FFprobePath: fp, TempDir: filepath.Join(working, "transcode"), HWAccel: "none"}, logger, transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	const nativeName = "Channel.Quality.Aurora.2026.2160p.WEB-DL.H264.mkv"
	const baselineName = "Channel.Quality.Aurora.2026.1080p.WEB-DL.H264.mkv"
	nativePath := filepath.Join(working, nativeName)
	replaceWith := filepath.Join(working, "replacement.mkv")
	fixture := filepath.Join(dir, nativeName)
	channelQualityCopy(t, fixture, nativePath)
	channelQualityCopy(t, fixture, replaceWith)
	st, err := os.Stat(nativePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replaceWith, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	const fixtureDuration = 24 * time.Second
	ordinaryFile := mkv("BASE", 6<<20, fixtureDuration)
	ordinaryFile.Name = baselineName
	better := core.Release{
		ID: "local:fixture-native", GUID: "local-file:17", Name: nativeName, Protocol: "direct", Size: st.Size(),
		Info: core.ReleaseInfo{Title: "Channel Quality Aurora", Year: 2026, Height: 2160, VideoCodec: "h264"},
	}
	h := newHarness(t, []*fakeRelease{ordinaryFile}, []string{ordinaryFile.ID},
		func(_ *harness, opts *Options) { opts.ChunkSize = 256 << 10 })
	h.catalog.titles[movieKey].Title, h.catalog.titles[movieKey].Year = "Channel Quality Aurora", 2026
	h.m.deps.Catalog = channelUpgradeTestCatalog{h.catalog}
	h.m.deps.Resolver = channelUpgradeTestResolver{h.resolver, better}
	h.m.deps.Transcoder = manager
	h.m.deps.OpenResolution = func(_ context.Context, r *core.Resolution) (core.MediaSource, error) {
		path := filepath.Join(dir, baselineName)
		if r.Release.ID == better.ID {
			path = nativePath
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		return pacedChannelFixture{File: f, release: r.Release.ID, size: st.Size()}, nil
	}
	h.m.SetChannelUpgradeLocalPayload(func(_ context.Context, r core.Release) ([]byte, error) {
		return []byte(fmt.Sprintf("ETHER-LOCAL/1\n{\"localRef\":%q,\"releaseId\":%q}", r.GUID, r.ID)), nil
	})

	caps := defaultCaps("cold-channel")
	caps.BroadcastBitrateKbps = 3000
	const group = "broadcast-real-pinned-fixture"
	start := time.Now()
	ordinary, err := h.m.PrepareChannel(ctx, owner, movieKey, caps, group)
	if err != nil || ordinary.SourceReleaseID() != ordinaryFile.ID {
		t.Fatalf("ordinary fallback: %v %v", ordinary, err)
	}
	defer h.m.Stop(ordinary.ID)
	t.Logf("ordinary source prepared in %s", time.Since(start).Round(time.Millisecond))
	caps.BroadcastReadyRelease = ordinary.SourceReleaseID()
	upgrade, err := h.m.PrepareChannelUpgrade(ctx, owner, movieKey, caps, group, core.ChannelSourceUpgrade{MaxHeight: 2160, HDR: true})
	if err != nil {
		t.Fatal(err)
	}
	defer h.m.Stop(upgrade.ID)
	if v := upgrade.Info.Video(); upgrade.SourceReleaseID() != better.ID || v == nil || v.Width != 3840 || v.Height != 2160 {
		t.Fatalf("the source trial did not open native 4K: %+v", upgrade.Info)
	}
	format := transcode.RawFormat{Width: 3840, Height: 2160, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}
	decoder, err := manager.StartDecoder(ctx, transcode.DecoderRequest{SessionID: upgrade.ID, InputURL: h.m.InputURL(upgrade.ID), Format: format})
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	frames := func(n int) {
		for range n {
			frame, err := decoder.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(frame.Video) != 3840*2160*3/2 {
				t.Fatalf("invalid native frame size: %d", len(frame.Video))
			}
			frame.ReleaseVideo()
		}
	}
	frames(60)
	if !h.m.BeginChannelUpgradeSample(upgrade.ID) {
		t.Fatal("could not start timing 4K source delivery")
	}
	sample := time.Now()
	frames(300)
	speed := 10 / time.Since(sample).Seconds()
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	proof := core.ChannelDecodeProof{Format: "3840x2160@30/1 yuv420p", Route: "cpu", Media: 10 * time.Second, Speed: speed, At: time.Now()}
	if ok, reason := h.m.ConfirmChannelUpgrade(ctx, upgrade.ID, proof); !ok {
		t.Fatalf("real decoder and source trial at %.2fx: %s", speed, reason)
	}
	trial := h.m.channelUpgradeGeneration(upgrade.ID).channelUpgrade.Load()
	trial.mu.Lock()
	freshBytes, readSpan := trial.bytes, trial.lastRead.Sub(trial.firstRead)
	trial.mu.Unlock()
	t.Logf("native 4K: 10s at %.2fx, %.1f MiB fresh in %s, proof at %s after ordinary source request",
		speed, float64(freshBytes)/(1<<20), readSpan.Round(time.Millisecond), time.Since(start).Round(time.Millisecond))
	if !h.m.ChannelUpgradeCurrent(upgrade.ID, proof) {
		t.Fatal("fresh native 4K proof was not usable")
	}
	if err := os.Rename(replaceWith, nativePath); err != nil {
		t.Fatal(err)
	}
	if h.m.ChannelUpgradeCurrent(upgrade.ID, proof) {
		t.Fatal("same-size, same-mtime replacement inherited native 4K proof")
	}
	if ps, ok := h.m.Session(ordinary.ID); !ok || ps.SourceReleaseID() != ordinaryFile.ID {
		t.Fatal("invalidating the optional 4K source interrupted the ordinary fallback")
	}
}

func channelQualityCopy(t *testing.T, from, to string) {
	t.Helper()
	in, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(out, in)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("copy fixture: %v, close: %v", err, closeErr)
	}
}

package transcode

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestDownloadWatchdogMidStreamStallRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			out := cmd.Args[len(cmd.Args)-1]
			if err := os.WriteFile(out, []byte("partial"), 0o644); err != nil {
				return err
			}
			if cmd.Stdout != nil {
				_, _ = io.WriteString(cmd.Stdout, "frame=10\nout_time_us=10000000\nprogress=continue\n")
			}
			<-ctx.Done()
			return ctx.Err()
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 200 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		_, _, err = d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: downloadInfo(), AudioStream: -1,
		}, nil)
		if err == nil || !errors.Is(err, errDownloadStalled) {
			t.Fatalf("err = %v, want errDownloadStalled", err)
		}
		var srcErr *core.DownloadSourceError
		if !errors.As(err, &srcErr) {
			t.Fatalf("err = %v, want *core.DownloadSourceError for mid-stream stall", err)
		}
	})
}

func TestDownloadWatchdogSurvivesPostEOFFinalization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			out := cmd.Args[len(cmd.Args)-1]
			if cmd.Stdout != nil {
				// Report 99.5% of the 100s film duration, then pause past stallTimeout
				// simulating MP4 +faststart trailer relocation with no progress lines.
				_, _ = io.WriteString(cmd.Stdout, "frame=2400\nout_time_us=99500000\nprogress=continue\n")
			}
			select {
			case <-time.After(450 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			return os.WriteFile(out, []byte("faststart-mp4"), 0o644)
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 200 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		path, size, err := d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: downloadInfo(), AudioStream: -1,
		}, nil)
		if err != nil {
			t.Fatalf("RemuxDownload killed during finalization: %v", err)
		}
		if size != int64(len("faststart-mp4")) {
			t.Fatalf("size = %d, want %d", size, len("faststart-mp4"))
		}
		d.ReleaseDownload(path)
	})
}

func TestDownloadWatchdogKeepsAliveWhilePartFileUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			out := cmd.Args[len(cmd.Args)-1]
			if err := os.WriteFile(out, []byte("chunk"), 0o644); err != nil {
				return err
			}
			written, err := os.Stat(out)
			if err != nil {
				return err
			}
			// Unknown duration and no -progress updates, but mtime advances (like +faststart shift).
			for i := 0; i < 6; i++ {
				select {
				case <-time.After(90 * time.Millisecond):
				case <-ctx.Done():
					return ctx.Err()
				}
				now := written.ModTime().Add(time.Duration(i+1) * time.Second)
				if err := os.Chtimes(out, now, now); err != nil {
					return err
				}
			}
			return nil
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 250 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		info := downloadInfo()
		info.Duration = 0
		path, _, err := d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: info, AudioStream: -1,
		}, nil)
		if err != nil {
			t.Fatalf("RemuxDownload killed while part mtime advanced: %v", err)
		}
		d.ReleaseDownload(path)
	})
}

func TestDownloadWatchdogFinalizeTimeoutNotSourceError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := downloadFinalizeTimeout
		downloadFinalizeTimeout = 300 * time.Millisecond
		t.Cleanup(func() { downloadFinalizeTimeout = orig })

		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			if cmd.Stdout != nil {
				_, _ = io.WriteString(cmd.Stdout, "frame=2400\nout_time_us=100000000\nprogress=continue\n")
			}
			<-ctx.Done()
			return ctx.Err()
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 100 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		_, _, err = d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: downloadInfo(), AudioStream: -1,
		}, nil)
		if err == nil || !errors.Is(err, errDownloadFinalizeStalled) {
			t.Fatalf("err = %v, want errDownloadFinalizeStalled", err)
		}
		var srcErr *core.DownloadSourceError
		if errors.As(err, &srcErr) {
			t.Fatalf("err = %v, must not be wrapped as *core.DownloadSourceError", err)
		}
	})
}

func TestDownloadWatchdogFinalizeTimeoutWithSourceErrorRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := downloadFinalizeTimeout
		downloadFinalizeTimeout = 300 * time.Millisecond
		t.Cleanup(func() { downloadFinalizeTimeout = orig })

		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			if cmd.Stdout != nil {
				_, _ = io.WriteString(cmd.Stdout, "frame=2400\nout_time_us=100000000\nprogress=end\n")
			}
			if cmd.Stderr != nil {
				_, _ = io.WriteString(cmd.Stderr, "HTTP error 500 Internal Server Error\n")
			}
			<-ctx.Done()
			return ctx.Err()
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 100 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		_, _, err = d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: downloadInfo(), AudioStream: -1,
		}, nil)
		if err == nil || !errors.Is(err, errDownloadFinalizeStalled) {
			t.Fatalf("err = %v, want errDownloadFinalizeStalled", err)
		}
		var srcErr *core.DownloadSourceError
		if !errors.As(err, &srcErr) {
			t.Fatalf("err = %v, want *core.DownloadSourceError when stderr reports a source error", err)
		}
	})
}

func TestDownloadWatchdogLastMinuteLongFilmStallsFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := downloadFinalizeTimeout
		downloadFinalizeTimeout = 2 * time.Second
		t.Cleanup(func() { downloadFinalizeTimeout = orig })

		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			if cmd.Stdout != nil {
				// 1h59m00s of a 2h film: 60s left, inside the old w.film/100 (72s) window.
				_, _ = io.WriteString(cmd.Stdout, "frame=171360\nout_time_us=7140000000\nprogress=continue\n")
			}
			<-ctx.Done()
			return ctx.Err()
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 150 * time.Millisecond
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		info := downloadInfo()
		info.Duration = 2 * time.Hour
		start := time.Now()
		_, _, err = d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: info, AudioStream: -1,
		}, nil)
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, errDownloadStalled) {
			t.Fatalf("err = %v, want errDownloadStalled", err)
		}
		var srcErr *core.DownloadSourceError
		if !errors.As(err, &srcErr) {
			t.Fatalf("err = %v, want *core.DownloadSourceError", err)
		}
		if elapsed >= downloadFinalizeTimeout {
			t.Fatalf("elapsed = %v, want well before downloadFinalizeTimeout (%v)", elapsed, downloadFinalizeTimeout)
		}
	})
}

func TestDownloadWatchdogDisabledStaysOffNearEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := downloadFinalizeTimeout
		downloadFinalizeTimeout = 150 * time.Millisecond
		t.Cleanup(func() { downloadFinalizeTimeout = orig })

		fr := newFakeRunner()
		fr.runFunc = func(ctx context.Context, cmd Command) error {
			if !hasArg(cmd.Args, "-movflags") {
				return errUnhandled
			}
			out := cmd.Args[len(cmd.Args)-1]
			if cmd.Stdout != nil {
				_, _ = io.WriteString(cmd.Stdout, "frame=2400\nout_time_us=100000000\nprogress=end\n")
			}
			select {
			case <-time.After(350 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
			return os.WriteFile(out, []byte("mp4"), 0o644)
		}
		m := newTestManager(t, fr, config.Transcode{})
		m.opts.stallTimeout = 0
		d, err := m.NewDownloadRemuxer(config.Downloads{})
		if err != nil {
			t.Fatalf("NewDownloadRemuxer: %v", err)
		}

		path, size, err := d.RemuxDownload(context.Background(), core.DownloadRemuxRequest{
			InputURL: "http://127.0.0.1/source", Info: downloadInfo(), AudioStream: -1,
		}, nil)
		if err != nil {
			t.Fatalf("RemuxDownload failed with watchdog disabled: %v", err)
		}
		if size != int64(len("mp4")) {
			t.Fatalf("size = %d, want %d", size, len("mp4"))
		}
		d.ReleaseDownload(path)
	})
}

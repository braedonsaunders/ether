package transcode

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestOpenEncoderAtStart(t *testing.T) {
	for _, name := range []string{"film", "restart", "channel", "unsupported", "partial", "opencl", "slow", "concurrent", "hang"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int32
				var began time.Time
				start := func() *Manager {
					began = time.Now()
					fr := newFakeRunner()
					if name == "opencl" {
						fr.hwaccels += "opencl\n"
						fr.filters += " .. tonemap_opencl V->V OpenCL tone mapping\n"
					}
					fr.runFunc = func(ctx context.Context, c Command) error {
						if name == "opencl" && argValue(c.Args, "-init_hw_device") == openCLDevice {
							return syscall.EAGAIN
						}
						enc := argValue(c.Args, "-c:v")
						if name == "partial" && enc == "hevc_videotoolbox" {
							return syscall.EAGAIN
						}
						if enc != "h264_videotoolbox" {
							return errUnhandled
						}
						n := attempts.Add(1)
						switch name {
						case "opencl", "unsupported":
							fmt.Fprintln(c.Stderr, "Encoder not supported")
							return errors.New("exit status 1")
						case "partial":
							return errUnhandled
						case "hang":
							if n > 1 {
								<-ctx.Done()
								return ctx.Err()
							}
						case "concurrent", "slow":
							if n > 1 {
								time.Sleep(1500 * time.Millisecond)
								return nil
							}
						}
						if time.Since(began) < 5*time.Minute {
							return syscall.EAGAIN
						}
						return nil
					}
					m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(func() bool { return false }))
					m.StartHardwareDetection()
					time.Sleep(2 * time.Minute)
					return m
				}
				m := start()
				if name == "restart" {
					if err := m.Close(); err != nil {
						t.Fatal(err)
					}
					attempts.Store(0)
					m = start()
				}
				if attempts.Load() != 1 {
					t.Fatalf("initial checks %d", attempts.Load())
				}
				open := func(id string, copyVideo bool) *hardwareState {
					req := transcodeRequest(t, id)
					if copyVideo {
						req = remuxRequest(t, id, time.Minute)
					}
					req.LazyStart = true
					if name == "channel" {
						req.LiveInput = true
						req.Info.Duration = 0
					}
					before := time.Now()
					m.prepareEncoder(t.Context(), req.Decision.EncodesVideo(req.Info))
					s := m.hardware()
					elapsed := time.Since(before)
					if elapsed != 0 {
						t.Errorf("%s waited %s", id, elapsed)
					}
					t.Logf("%s extra wait %s, %s", id, elapsed, s.hw.Name)
					return s
				}
				open("copy", true)
				time.Sleep(10 * time.Second)
				if attempts.Load() != 1 {
					t.Fatal("copy ran a probe")
				}
				if name == "concurrent" {
					for i := range 10 {
						go func() { open(fmt.Sprint("film", i), false) }()
						time.Sleep(300 * time.Millisecond)
					}
				} else {
					first := open("first", false)
					if name != "partial" && first.hw.Name != AccelNone {
						t.Fatal("first start did not use software")
					}
				}
				if name == "film" {
					time.Sleep(6 * time.Second)
					open("zap", false)
				}
				time.Sleep(30 * time.Second)
				switch name {
				case "partial", "unsupported", "opencl":
					if attempts.Load() != 1 {
						t.Fatal("unnecessary probe")
					}
					return
				case "hang":
					for i := range 10 {
						open(fmt.Sprint("zap", i), false)
						time.Sleep(300 * time.Millisecond)
					}
					if attempts.Load() != 2 {
						t.Fatal("hanging probe never started")
					}
					return
				case "slow", "concurrent":
					if attempts.Load() != 2 {
						t.Fatalf("wanted one shared retry, got %d", attempts.Load()-1)
					}
				default:
					if attempts.Load() != 2 {
						t.Fatal("busy card not tried at first start")
					}
					time.Sleep(4 * time.Minute)
					open("after-release", false)
					time.Sleep(30 * time.Second)
				}
				if got := open("next", false).hw.Name; got != AccelVideoToolbox {
					t.Fatalf("card not recovered: %s", got)
				}
			})
		})
	}
}

func TestOpenEncoderWaitingForQuiet(t *testing.T) {
	for _, name := range []string{"minute", "preempted idle", "identity", "settings", "viewer ended", "shutdown"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var idle atomic.Bool
				var calls atomic.Int32
				var resumed, started atomic.Bool
				fr := newFakeRunner()
				fr.runFunc = func(ctx context.Context, c Command) error {
					if hasArg(c.Args, "-version") && besideViewers(ctx) {
						started.Store(true)
					}
					if argValue(c.Args, "-c:v") != "h264_videotoolbox" {
						return errUnhandled
					}
					n := calls.Add(1)
					if n == 1 {
						return syscall.EAGAIN
					}
					if !besideViewers(ctx) || name == "shutdown" {
						<-ctx.Done()
						return ctx.Err()
					}
					resumed.Store(true)
					return nil
				}
				makeManager := func() *Manager {
					m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), func(o *options) {
						o.hardwareIdentity = func() ([]string, error) {
							return []string{fmt.Sprint("GPU:driver", name == "identity" && resumed.Load())}, nil
						}
					}, WithHardwareProbeIdle(idle.Load))
					m.StartHardwareDetection()
					return m
				}
				m := makeManager()
				time.Sleep(2 * time.Minute)
				switch name {
				case "minute":
					if err := m.Close(); err != nil {
						t.Fatal(err)
					}
					m = makeManager()
					time.Sleep(5 * time.Second)
				case "preempted idle":
					idle.Store(true)
					time.Sleep(3 * time.Second)
					if calls.Load() != 2 {
						t.Fatalf("no retry: %d", calls.Load())
					}
					idle.Store(false)
					defer vaapiCalibration.beginEncode()()
					synctest.Wait()
				case "settings":
					go m.prepareEncoder(t.Context(), true)
					time.Sleep(100 * time.Millisecond)
					cfg := m.cfg
					cfg.HWAccel = AccelVideoToolbox
					started.Store(false)
					m.UpdateConfig(cfg)
					time.Sleep(900 * time.Millisecond)
					if !started.Load() {
						t.Fatal("settings left the replacement check waiting")
					}
					return
				case "viewer ended", "shutdown":
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan struct{})
					go func() { m.prepareEncoder(ctx, true); close(done) }()
					time.Sleep(100 * time.Millisecond)
					if name == "viewer ended" {
						cancel()
					} else if err := m.Close(); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Fatal("start still waiting")
					}
					return
				}
				started.Store(false)
				before := time.Now()
				m.prepareEncoder(t.Context(), true)
				if time.Since(before) != 0 {
					t.Fatal("start waited for the worker")
				}
				defer vaapiCalibration.beginEncode()()
				time.Sleep(time.Second)
				if !started.Load() {
					t.Fatal("worker still waiting after one second")
				}
				time.Sleep(10 * time.Second)
				if name == "identity" && calls.Load() != 3 {
					t.Fatalf("wanted a repeat after driver change, got %d calls", calls.Load())
				}
				if !resumed.Load() || m.HWAccel().Name != AccelVideoToolbox {
					t.Fatal("worker still waiting for quiet")
				}
			})
		})
	}
}

func TestOpenEncoderIgnoresDecoder(t *testing.T) {
	for _, args := range [][]string{
		{"-c:v", "h264_qsv", "-i", "sample", "-f", "null", "-"},
		{"-init_hw_device", openCLDevice, "-i", "nullsrc", "-f", "null", "-"},
		{"-i", "color", "-c:v", "libx264", "-f", "null", "-"},
	} {
		fr := newFakeRunner()
		fr.runFunc = func(context.Context, Command) error { return syscall.EAGAIN }
		d := hwDetector{ffmpeg: "ffmpeg", runner: fr, checks: &encoderChecks{answers: map[string]string{}}}
		if d.testRun(t.Context(), args) == nil || d.checks.encoderOpen {
			t.Errorf("treated %v as an encoder retry", args)
		}
	}
}

// Exercise both public entry points outside synctest: encoder cleanup uses
// process-wide workers that must not inherit the simulated clock.
func TestOpenEncoderFilmAndChannel(t *testing.T) {
	for _, kind := range []string{"film", "channel"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			fr := newFakeRunner()
			var busy atomic.Bool
			fr.runFunc = func(_ context.Context, cmd Command) error {
				if argValue(cmd.Args, "-c:v") == "h264_videotoolbox" && !busy.Load() {
					return syscall.EAGAIN
				}
				return errUnhandled
			}
			options := []Option{WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), testHardwareIdentity("GPU:driver1"), WithHardwareProbeIdle(func() bool { return !busy.Load() })}
			if kind == "channel" {
				options = append(options, WithRunner(&continuousHardwareRunner{fakeRunner: fr}))
			}
			m := newDeferredManagerIn(t, fr, dir, options...)
			m.StartHardwareDetection()
			awaitHardwareDetection(t, m)
			busy.Store(true)
			if m.HWAccel().Name != AccelNone {
				t.Fatal("expected refused card")
			}
			start := func(id string) string {
				if kind == "channel" {
					e, err := m.StartEncoder(t.Context(), EncoderRequest{SessionID: id, Source: RawFormat{Width: 320, Height: 180, FPSNum: 30, FPSDen: 1, SampleRate: 48000, Channels: 2, PixelFormat: "yuv420p"}})
					if err != nil {
						t.Fatal(err)
					}
					defer e.Close()
					return e.(*continuousEncoder).hardware().hw.Name
				}
				req := transcodeRequest(t, id)
				req.LazyStart = true
				s := startSession(t, m, req)
				defer s.Close()
				return s.hardware().hw.Name
			}
			start("first")
			deadline := time.After(30 * time.Second)
			for m.detecting.Load() {
				select {
				case <-deadline:
					t.Fatal("worker did not publish")
				case <-time.After(10 * time.Millisecond):
				}
			}
			if got := start("next"); got != AccelVideoToolbox {
				t.Fatalf("next %s: %s", kind, got)
			}
		})
	}
}

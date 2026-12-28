package transcode

import (
	"context"
	"log/slog"
	"math"
	"runtime/debug"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// held is a value that the test changes while a measurement reads it.
type held[T any] struct {
	mu sync.Mutex
	v  T
}

func (h *held[T]) get() T {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.v
}

func (h *held[T]) set(v T) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.v = v
}

// The speed that nearly every HDR film asks for is known without a Play. It is
// measured in a quiet moment, never in a viewer's way, and what is kept is right.
func TestUsualToneSpeedNeedsNoPlay(t *testing.T) {
	type server struct {
		*Manager
		cache     *vaapiSpeedCache
		decode    *decodeProbeCache
		upgrading held[bool]
		syncing   held[bool]
		load      held[float64]
		took      held[time.Duration] // one conversion of the three seconds
		samples   int
	}
	run := func(name string, test func(t *testing.T, s *server)) {
		t.Run(name, func(t *testing.T) {
			db, dir := store.OpenTest(t), t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				s := &server{}
				s.took.set(time.Second)
				s.Manager = &Manager{tempDir: dir, log: slog.New(slog.DiscardHandler)}
				s.opts.hardwareCachePath, s.opts.decodeDB = "managed", db
				s.opts.channelCheckReady = func() bool { return !s.upgrading.get() }
				s.opts.firstSync = func() bool { return s.syncing.get() }
				s.opts.cpuLoad = func() float64 { return s.load.get() }
				s.runner = sourceProbeTestRunner{run: func(ctx context.Context, cmd Command) error {
					if argValue(cmd.Args, "-c:v") == "libx265" {
						s.samples++
						return nil
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(s.took.get()):
						return nil
					}
				}}
				st := &hardwareState{hw: core.HWAccel{Name: AccelVAAPI, Encoders: []string{"h264_vaapi", "hevc_vaapi"}},
					feat: features{filters: map[string]bool{"tonemapx": true, "scale_vaapi": true}, encoders: map[string]bool{"h264_vaapi": true, "hevc_vaapi": true}}}
				s.decode = newDecodeProbeCache(nil, "", "", dir, nil)
				defer s.decode.close()
				s.decode.db = db
				s.decode.restoreHardwareCache(cachedHardwareDevice{DecodeBuild: "ffmpeg-build", DecodeIdentity: "gpu-driver"})
				st.feat.decode = s.decode
				st.feat.vaapiToneMap = func(vaapiToneKey) vaapiToneMethod { return "" }
				s.cache = newVAAPISpeedCacheFor(s.Manager, st)
				st.vaapiSpeed = s.cache
				defer s.cache.close()
				s.state.Store(st)
				s.loadHardwareMeasurements(t.Context(), st, s.decode)
				test(t, s)
			})
		})
	}
	// pass is what the server does once a second.
	pass := func(s *server, d time.Duration) {
		for range d / time.Second {
			if st := s.currentHardware(); hasObservedHardwareFormats(st) && s.hardwareChecksIdle() {
				s.probeObservedFormats(st)
			}
			time.Sleep(time.Second)
			synctest.Wait()
		}
	}
	known := func(s *server) (n int) {
		for _, encoder := range []string{"h264_vaapi", "hevc_vaapi"} {
			for _, output := range []int{720, 1080, 2160} {
				if _, ok := s.cache.measured(vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: encoder}, input: 2160, output: output}); ok {
					n++
				}
			}
		}
		return n
	}
	want := func(t *testing.T, s *server, speeds, samples int) {
		t.Helper()
		if known(s) != speeds || s.samples != samples {
			t.Fatalf("%d speeds known after %d measurements, want %d after %d", known(s), s.samples, speeds, samples)
		}
	}

	run("a new server", func(t *testing.T, s *server) {
		s.decode.running = true // finds out how the card converts HDR
		pass(s, time.Hour)
		want(t, s, 0, 0)
		s.decode.running = false
		s.upgrading.set(true)
		pass(s, time.Hour)
		s.upgrading.set(false)
		limit := debug.SetMemoryLimit(usualMemory - 1)
		pass(s, time.Hour)
		debug.SetMemoryLimit(math.MaxInt64)
		defer debug.SetMemoryLimit(limit)
		want(t, s, 0, 0)
		pass(s, time.Minute)
		want(t, s, 6, 6)
		pass(s, time.Hour)
		want(t, s, 6, 6)
	})
	run("beside the first catalogue sync", func(t *testing.T, s *server) {
		// The first film may begin long before the sync has ended.
		key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: "h264_vaapi"}, input: 2160, output: 1080}
		speed := func() float64 {
			result, _ := s.cache.measured(key)
			return result.cpu
		}
		stored := func() (n int, cpu float64) {
			fresh := newVAAPISpeedCacheFor(s.Manager, s.currentHardware())
			defer fresh.close()
			fresh.loadStored(t.Context(), s.decode)
			if entry := fresh.runs[key]; entry != nil {
				cpu = entry.result.cpu
			}
			return len(fresh.runs), cpu
		}
		s.syncing.set(true)
		s.load.set(100)
		s.took.set(2 * time.Second)
		pass(s, 2*time.Minute)
		want(t, s, 6, 6)
		if n, _ := stored(); speed() != 1.5 || n != 0 {
			t.Fatalf("%.1fx beside the sync, %d speeds stored for good", speed(), n)
		}
		// The sync made the card look slower than it is, and later films share that
		// speed. It holds until the true one is known, also when that is broken off.
		s.syncing.set(false)
		s.load.set(0)
		s.took.set(4 * time.Second)
		pass(s, 2*time.Second)
		opened := s.PlayStarts()
		pass(s, 2*time.Second)
		if s.samples != 7 || speed() != 1.5 {
			t.Fatalf("%.1fx after measurement %d, which a film ended", speed(), s.samples)
		}
		s.took.set(time.Second)
		opened()
		pass(s, 2*time.Minute)
		// 4K to 4K on the processor alone is never stored.
		if n, cpu := stored(); speed() != 3 || n != 4 || cpu != 3 {
			t.Fatalf("%.1fx after the sync, %d stored, this one with %.1fx", speed(), n, cpu)
		}
		samples := s.samples
		pass(s, time.Hour)
		want(t, s, 6, samples)
	})
	run("a film asks beside the first catalogue sync", func(t *testing.T, s *server) {
		// What a film asked for is measured in the first moment without viewers.
		key := vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHLG, encoder: "h264_vaapi"}, input: 2160, output: 720}
		s.syncing.set(true)
		s.took.set(4 * time.Second)
		s.cache.demand(key)
		pass(s, time.Minute)
		if result, ok := s.cache.measured(key); !ok || result.cpu != 0.75 {
			t.Fatalf("measured %.2fx beside the sync (%t)", result.cpu, ok)
		}
		s.syncing.set(false)
		s.took.set(time.Second)
		pass(s, 2*time.Minute)
		if result, _ := s.cache.measured(key); result.cpu != 3 {
			t.Fatalf("%.2fx is still what the sync left of it", result.cpu)
		}
		fresh := newVAAPISpeedCacheFor(s.Manager, s.currentHardware())
		defer fresh.close()
		fresh.loadStored(t.Context(), s.decode)
		if entry := fresh.runs[key]; entry == nil || entry.result.cpu != 3 {
			t.Fatalf("stored for good: %+v", entry)
		}
	})
	run("the first catalogue sync ends during a slow measurement", func(t *testing.T, s *server) {
		s.syncing.set(true)
		s.took.set(4 * time.Second)
		pass(s, 2*time.Second)
		want(t, s, 0, 1)
		s.syncing.set(false)
		pass(s, 10*time.Second)
		s.took.set(time.Second)
		pass(s, time.Minute) // no ten minutes of rest for what the sync did
		if known(s) != 6 {
			t.Fatalf("%d speeds known a minute after the sync", known(s))
		}
	})
	run("a slow answer beside the first catalogue sync", func(t *testing.T, s *server) {
		s.syncing.set(true)
		s.took.set(4 * time.Second)
		pass(s, 5*time.Minute)
		want(t, s, 0, 2) // says nothing about the card
		s.syncing.set(false)
		s.took.set(time.Second)
		pass(s, time.Minute) // measured again at once, not after its rest
		want(t, s, 6, 8)
	})
	run("a slow server is known as one after the sync", func(t *testing.T, s *server) {
		s.syncing.set(true)
		s.took.set(4 * time.Second)
		pass(s, 5*time.Minute)
		s.syncing.set(false)
		pass(s, 5*time.Minute)
		info := mustParse(t, "mkv_hevc_hdr10.json")
		if height, _ := vaapiToneMapCapForState(s.currentHardware(), info, core.Decision{ToneMap: true, VideoCodec: "h264", MaxHeight: 1080}); height == 0 || height > 720 {
			t.Fatalf("a card that is too slow may play HDR at %dp", height)
		}
	})
	run("after an update", func(t *testing.T, s *server) {
		// The rows of the version before get their new keys after the first read.
		for _, encoder := range []string{"h264_vaapi", "hevc_vaapi"} {
			for _, output := range []int{720, 1080, 2160} {
				s.cache.saveMeasurement(vaapiSpeedKey{vaapiToneKey: vaapiToneKey{source: rangeHDR10, encoder: encoder}, input: 2160, output: output},
					vaapiSpeedResult{cpu: 1.6, cpuScale: true})
			}
		}
		pass(s, time.Minute)
		want(t, s, 6, 0)
	})
	run("beside other programs", func(t *testing.T, s *server) {
		s.load.set(90)
		s.took.set(4 * time.Second)
		pass(s, (usualWaitsMost-1)*time.Second)
		want(t, s, 0, 0)
		pass(s, 5*time.Minute) // too slow, which says nothing beside other work
		want(t, s, 0, 2)
		pass(s, 7*time.Minute)
		want(t, s, 0, 4)
		pass(s, 10*time.Minute) // each rest is longer than the last
		want(t, s, 0, 4)
		s.took.set(time.Second) // fast enough even so
		pass(s, 20*time.Minute)
		want(t, s, 6, 10)
	})
	run("a film that is not converted starts", func(t *testing.T, s *server) {
		s.took.set(4 * time.Second)
		pass(s, 2*time.Second)
		want(t, s, 0, 1)
		opened := s.PlayStarts()
		pass(s, time.Minute)
		opened()
		pass(s, pictureAfter-time.Second)
		want(t, s, 0, 1)
		s.took.set(time.Second)
		pass(s, time.Minute)
		want(t, s, 6, 7)
	})
}

package transcode

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestIdleRetryOnlyPublishesChanges(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		var tries atomic.Int32
		fr.runFunc = func(_ context.Context, c Command) error {
			if argValue(c.Args, "-c:v") == "h264_videotoolbox" && tries.Add(1) <= 3 {
				return syscall.EAGAIN
			}
			return errUnhandled
		}
		path := CapabilityCachePath(dir, "hardware.json")
		m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(path), testHardwareIdentity("GPU:driver1"))
		var log strings.Builder
		m.log = slog.New(slog.NewTextHandler(&log, nil))
		m.StartHardwareDetection()
		synctest.Wait()
		stat := func() os.FileInfo {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			return info
		}
		first, st := stat(), m.currentHardware()
		if tries.Load() != 1 || !strings.Contains(log.String(), "transcoder ready") {
			t.Fatalf("initial run: %s", log.String())
		}
		log.Reset()
		for i, delay := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			time.Sleep(delay)
			synctest.Wait()
			changed := i == 2
			if changed {
				// A recovered card first checks its decode formats. The next
				// idle tick writes that complete snapshot.
				time.Sleep(time.Second)
				synctest.Wait()
			}
			if tries.Load() != int32(i+2) || (st != m.currentHardware()) != changed || !os.SameFile(first, stat()) != changed || (log.Len() > 0) != changed {
				t.Errorf("retry %d: %d probes, state changed %t, file changed %t, log bytes %d", i, tries.Load(), st != m.currentHardware(), !os.SameFile(first, stat()), log.Len())
			}
		}
		if m.HWAccel().Name != AccelVideoToolbox {
			t.Fatal("missing recovered card")
		}
	})
}

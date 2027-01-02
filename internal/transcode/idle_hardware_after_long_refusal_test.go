package transcode

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestIdleHardwareAfterLongRefusal(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		fr := newFakeRunner()
		var asks atomic.Int32
		begin := time.Now()
		fr.runFunc = func(_ context.Context, cmd Command) error {
			if argValue(cmd.Args, "-c:v") == "h264_videotoolbox" {
				asks.Add(1)
				if time.Since(begin) < 20*time.Second {
					fmt.Fprintln(cmd.Stderr, "Resource temporarily unavailable")
					return errors.New("exit status 1")
				}
			}
			return errUnhandled
		}
		m := newDeferredManagerIn(t, fr, dir, WithHardwareCapabilityCache(CapabilityCachePath(dir, "hardware.json")), testHardwareIdentity("GPU:driver1"))
		m.StartHardwareDetection()
		awaitHardwareDetection(t, m)
		time.Sleep(time.Hour)
		if m.HWAccel().Name != AccelVideoToolbox {
			t.Fatalf("20s busy then idle for the rest of the hour, %d asks, device %s", asks.Load(), m.HWAccel().Name)
		}
	})
}

package transcode

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

// A server that is killed during its channel check must not start the same check
// again after every restart. The owner's Re-test and a new release still do.
func TestKilledChannelCheckIsNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "channel-capability.json")
		start := func(id channelIdentity, measure func(context.Context) (ChannelCapability, error)) (*Manager, func(channelIdentity), func()) {
			m, _, _ := ledgerManager(8)
			m.log = slog.New(slog.DiscardHandler)
			set := fakeIdentity(m, id)
			m.channelCheck.measure = measure
			ctx, cancel := context.WithCancel(t.Context())
			m.StartChannelCheck(ctx, path)
			time.Sleep(time.Hour)
			synctest.Wait()
			return m, set, func() { cancel(); synctest.Wait() }
		}
		marked := func() bool { _, err := os.Stat(path + channelCheckMark); return err == nil }
		pass := func(context.Context) (ChannelCapability, error) { return withUHD(storedCheck(8, ""), 2.2), nil }
		id := channelIdentity{hardware: "card", check: "release 1"}

		// An orderly stop leaves nothing behind, also when the check returns late.
		var running []byte
		_, _, stop := start(id, func(ctx context.Context) (ChannelCapability, error) {
			var err error
			if running, err = os.ReadFile(path + channelCheckMark); err != nil {
				t.Errorf("the check started without its mark: %v", err)
			}
			<-ctx.Done()
			time.Sleep(time.Minute)
			return ChannelCapability{}, ctx.Err()
		})
		stop()
		if marked() {
			t.Fatal("an orderly stop counts as a kill")
		}
		m, _, stop := start(id, func(ctx context.Context) (ChannelCapability, error) {
			return ChannelCapability{}, ctx.Err()
		})
		stop()
		if m.channelCheck.runs.Load() == 0 {
			t.Fatal("the check did not run again after an orderly stop")
		}

		// Killed: what was on disk during the check is still there.
		killed := func() {
			if err := os.WriteFile(path+channelCheckMark, running, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		killed()
		var set func(channelIdentity)
		m, set, stop = start(id, pass)
		if _, ok := m.ChannelCapability(); ok || m.channelCheck.runs.Load() != 0 {
			t.Fatalf("%d checks after one that killed the server", m.channelCheck.runs.Load())
		}
		set(channelIdentity{hardware: "card", check: "release 1", epoch: 1})
		time.Sleep(time.Minute)
		if _, ok := m.ChannelCapability(); !ok || m.channelCheck.runs.Load() != 1 || marked() {
			t.Fatalf("the owner's Re-test: %d checks, marked %t", m.channelCheck.runs.Load(), marked())
		}
		stop()

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		killed()
		m, _, stop = start(channelIdentity{hardware: "card", check: "release 2"}, pass)
		defer stop()
		if c, _ := m.ChannelCapability(); c.Checked != "release 2" || marked() {
			t.Fatalf("a new release: %+v, marked %t", c, marked())
		}
	})
}

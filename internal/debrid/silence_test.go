package debrid

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSilenceClock(t *testing.T) {
	at := func(seconds int) time.Time { return time.Unix(1_000_000+int64(seconds), 0) }
	for _, tc := range []struct {
		name string
		do   func(*silenceClock)
		want time.Duration // 20 seconds after the beginning
	}{
		{"nothing asked", func(*silenceClock) {}, 0},
		{"asked, and nothing came", func(c *silenceClock) { c.asked(at(0), false) }, 20 * time.Second},
		{"bytes came for a while", func(c *silenceClock) { c.asked(at(0), false); c.heard(at(5)); c.heard(at(12)) }, 8 * time.Second},
		{"a new request after a silent one", func(c *silenceClock) { c.asked(at(0), false); c.done(at(15), true); c.asked(at(16), false) }, 20 * time.Second},
		{"a rest after a silent one", func(c *silenceClock) { c.asked(at(0), false); c.done(at(15), true) }, 20 * time.Second},
		{"a rest after a refusal", func(c *silenceClock) { c.asked(at(0), false); c.heard(at(1)); c.done(at(1), false) }, 0},
		{"the player jumped away", func(c *silenceClock) { c.asked(at(0), false); c.done(at(3), false) }, 0},
		{"one of two goes", func(c *silenceClock) { c.asked(at(0), false); c.asked(at(1), false); c.done(at(3), false) }, 20 * time.Second},
		{"a drive wakes up", func(c *silenceClock) { c.asked(at(0), true) }, 0},
		{"a drive stops in the middle", func(c *silenceClock) { c.asked(at(0), true); c.heard(at(10)) }, 10 * time.Second},
		{"asked again long after a silence", func(c *silenceClock) { c.asked(at(-60), false); c.done(at(-45), true); c.asked(at(10), false) }, 10 * time.Second},
	} {
		var c silenceClock
		tc.do(&c)
		if got := c.silent(at(20)); got != tc.want {
			t.Errorf("%s: silent for %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The engine keeps the clock for a real response that stops in the middle, and for a
// server that refuses.
func TestFileTellsHowLongItsServerIsSilent(t *testing.T) {
	r := newEngineRig(t, 32*testBlock, -1)
	cfg := r.svc.Config()
	cfg.ReadAheadChunks = -1
	r.svc.UpdateConfig(cfg)
	r.media.stallEvery.Store(123)
	src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	silent := src.(core.SilentSource)
	if d := silent.SilentFor(); d != 0 {
		t.Fatalf("silent for %v before anything was asked", d)
	}
	done := make(chan error, 1)
	go func() {
		_, err := src.(readAtContexter).ReadAtContext(t.Context(), make([]byte, testBlock), 8*testBlock)
		done <- err
	}()
	for silent.SilentFor() < 50*time.Millisecond {
		select {
		case err := <-done:
			t.Fatalf("the read ended: %v", err)
		case <-t.Context().Done():
			t.Fatal("the silence isn't noticed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	r.media.stallEvery.Store(0)
	src.(*httpSource).f.e.hc.CloseIdleConnections()
	_ = src.Close()
	<-done
	if d := silent.SilentFor(); d != 0 {
		t.Errorf("silent for %v after the reader left", d)
	}
}

func TestARefusalIsNotSilence(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		var asked atomic.Int32
		r := newEngineRig(t, 32*testBlock, -1)
		r.eng.hc = &http.Client{Transport: startupTransport(func(req *http.Request) (*http.Response, error) {
			asked.Add(1)
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody, Request: req}, nil
		})}
		src, err := r.eng.Open(t.Context(), r.rel.ID, r.pl)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = src.(readAtContexter).ReadAtContext(t.Context(), make([]byte, testBlock), 8*testBlock)
		if d := src.(core.SilentSource).SilentFor(); d != 0 || asked.Load() == 0 {
			t.Errorf("%d: silent for %v after %d answers", status, d, asked.Load())
		}
		src.Close()
	}
}

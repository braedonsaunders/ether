package debrid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRealDebridDeadRememberedTorrentClearsPendingAnswer(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/torrents/info/dead-id" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     "dead-id",
				"hash":   hash,
				"status": "dead",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	opts := ProviderOptions{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Now:        func() time.Time { return now },
		paces:      &accountPaces{},
	}
	rd := newRealDebrid("rd-key", opts)
	key := answerKey{hash: hash}
	rd.pace.writeAnswer(context.Background(), key, learnedAnswer{verdict: answerPending, torrentID: "dead-id"}, now)

	_, err := rd.Acquire(context.Background(), AcquireRequest{
		InfoHash:   hash,
		Magnet:     "magnet:?xt=urn:btih:" + hash,
		CachedOnly: true,
		Choose:     func(files []File) (File, error) { return files[0], nil },
	})
	if !errors.Is(err, ErrGone) || !errors.Is(err, core.ErrNotCached) {
		t.Fatalf("dead remembered torrent err = %v, want ErrGone + ErrNotCached", err)
	}
	if ans := rd.pace.answer(context.Background(), key, now); ans.torrentID != "" || ans.verdict != "" {
		t.Fatalf("stale pending answer was not cleared: %+v", ans)
	}
}

// knownSweepBound is the most expired entries one write may reclaim; the
// sweep is incremental, so a write's cost does not grow with the account.
const knownSweepBound = 256

func seedExpiredKnown(svc *Service, now time.Time, n int) {
	svc.knownMu.Lock()
	defer svc.knownMu.Unlock()
	for i := 0; i < n; i++ {
		svc.known[fmt.Sprintf("p|%06d", i)] = knownState{cached: true, until: now.Add(-time.Minute)}
	}
	svc.known["p|perm"] = knownState{refused: true} // zero until: permanent
}

func TestKnownMapSweepIsBoundedPerWrite(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	svc := NewService(config.Debrid{}, Options{Now: func() time.Time { return now }})
	seedExpiredKnown(svc, now, 10*knownSweepThreshold)

	before := len(svc.known)
	svc.recordKnown(context.Background(), "p", "freshhash", "", true)
	svc.knownMu.Lock()
	removed := before + 1 - len(svc.known)
	svc.knownMu.Unlock()
	if removed > knownSweepBound {
		t.Fatalf("one write reclaimed %d entries, want at most %d", removed, knownSweepBound)
	}
}

func TestKnownMapSweepsExpiredEntries(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	svc := NewService(config.Debrid{}, Options{Now: func() time.Time { return now }})
	seedExpiredKnown(svc, now, knownSweepThreshold)

	// Writes drain the expired entries a bounded slice at a time, keeping
	// permanent refusals and live entries.
	for i := 0; i < 4*knownSweepThreshold; i++ {
		svc.recordKnown(context.Background(), "p", fmt.Sprintf("live%06d", i), "", true)
		svc.knownMu.Lock()
		expired := 0
		for _, v := range svc.known {
			if !v.until.IsZero() && !now.Before(v.until) {
				expired++
			}
		}
		_, hasPerm := svc.known["p|perm"]
		svc.knownMu.Unlock()
		if !hasPerm {
			t.Fatal("permanent refusal was swept")
		}
		if expired == 0 {
			return
		}
	}
	t.Fatal("expired entries were never reclaimed")
}

// A concurrent UpdateConfig replaces entry.cfg; readers must go through the
// entry's snapshot, as the writer does, or -race flags them.
func TestEntryConfigReadsSurviveConcurrentUpdateConfig(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	cfg := config.Debrid{CachedOnly: true, Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true, Priority: 1}}}
	p := newFakeProvider(config.DebridRealDebrid, nil, nil)
	svc := NewService(cfg, Options{NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return p, nil }})
	rels := []core.Release{{Protocol: core.ProtocolTorrent, InfoHash: hash, DebridCached: []string{config.DebridRealDebrid}}}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			next := cfg
			next.Providers = []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: testKey, Enabled: true, Priority: i}}
			svc.UpdateConfig(next)
		}
	}()
	for i := 0; i < 200; i++ {
		svc.ApplyHints(context.Background(), rels)
		_, _ = svc.CachedPackMatcher(context.Background(), rels[0])
		_, _ = svc.QueueDownload(context.Background(), rels[0])
	}
	close(stop)
	<-done
}

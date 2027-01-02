package livetv

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// After a restart the provider counts the old streams for some seconds. The first press
// then plays, and no sign-in is written off for having been full.
func TestARestartWritesNoFullSignInOff(t *testing.T) {
	o, media := strictMedia(t)
	for _, tc := range []struct {
		convert bool
		full    time.Duration
	}{{false, 2 * time.Second}, {true, 2 * time.Second}, {false, 4 * time.Second}, {true, 4 * time.Second}} {
		t.Run(fmt.Sprintf("converted=%t/%s", tc.convert, tc.full), func(t *testing.T) { restartPool(t, o, media, tc.convert, tc.full) })
	}
}

func restartPool(t *testing.T, o Options, media []byte, convert bool, full time.Duration) {
	p := newStrictProvider(t, media, 1, http.StatusForbidden, 0)
	o.HTTPClient = p.Client()
	s := testService(t, o)
	one := &ProviderAccount{Status: "Active", MaxConnections: 1, CheckedAt: time.Now().Add(-time.Hour)}
	src := Source{ID: "pool", Name: "Provider", LoginPool: true, Auth: &SourceAuth{Type: "xtream", Server: p.URL, Username: "first", Password: "secret"}, Account: one,
		Logins: []ProviderLogin{{ID: "a", Username: "a", Password: "other", Account: one}}}
	storePool(t, s, src)
	if _, err := s.SaveChannel(t.Context(), Channel{ID: "c1", Name: "C1", Number: "1", Kind: "iptv", Enabled: true, Transcode: convert, SourceID: src.ID, StreamURL: p.URL + "/live/first/secret/1.ts"}); err != nil {
		t.Fatal(err)
	}
	s.inputRelay.taps.noteBoot(time.Now())
	p.mu.Lock()
	p.taken = 1
	p.mu.Unlock()
	time.AfterFunc(full, func() { p.mu.Lock(); p.taken--; p.mu.Unlock() })
	if _, err := s.Tune(t.Context(), &core.User{ID: 1}, "c1", strictCaps); err != nil {
		t.Error(err)
	}
	src, _ = s.storedSourceByID(t.Context(), "pool")
	for _, a := range []*ProviderAccount{src.Account, src.Logins[0].Account} {
		if a != nil && a.Status == "Disabled" {
			t.Error("a full sign-in is written down as switched off")
		}
	}
}

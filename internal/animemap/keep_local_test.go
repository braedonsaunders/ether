package animemap

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep's cour lookup for a stored copy answers from the snapshot Keep has
// checked, and never loads or refreshes one for it.
func TestKeepLocalCour(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var hits atomic.Int32
	s := New(Options{URL: "https://map.invalid/main", CacheDir: t.TempDir(), TTL: 24 * time.Hour, Now: func() time.Time { return now },
		Client: &http.Client{Transport: mapTransport(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fixture))}, nil
		})}})
	keep := core.WithKeptBackground(t.Context())
	local := core.WithLocalResponse(keep)
	req := ep(1000, 1, 1, 1)
	unknown := func(when string, requests int32) {
		t.Helper()
		if _, _, err := s.LookupCour(local, req); !errors.Is(err, core.ErrSourceUnavailable) || hits.Load() != requests {
			t.Fatalf("%s: %v after %d requests", when, err, hits.Load())
		}
	}
	unknown("nothing loaded", 0)
	want, wantOK, err := s.LookupCour(keep, req)
	if err != nil {
		t.Fatal(err)
	}
	loaded := hits.Load()
	if got, ok, err := s.LookupCour(local, req); err != nil || got != want || ok != wantOK || hits.Load() != loaded {
		t.Fatalf("%+v %v %v after %d requests, want %+v %v after %d", got, ok, err, hits.Load(), want, wantOK, loaded)
	}
	now = now.Add(25 * time.Hour)
	unknown("expired", loaded)
}

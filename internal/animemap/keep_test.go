package animemap

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type mapTransport func(*http.Request) (*http.Response, error)

func (f mapTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestKeepAnimeLane(t *testing.T) {
	for _, mode := range []string{"blocked", "failure", "partial", "published", "interval"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var hits atomic.Int32
				gate := make(chan struct{})
				now := time.Unix(1800000000, 0)
				opts := Options{URL: "https://map.invalid/primary", CacheDir: dir, Now: func() time.Time { return now }, TTL: 24 * time.Hour}
				if mode == "partial" {
					opts.AnimeListsURL = "https://map.invalid/other"
				}
				opts.Client = &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
					status := 200
					if r.URL.Path == "/other" {
						status = 503
					} else if hits.Add(1) == 1 {
						switch mode {
						case "blocked":
							<-gate
							status = 503
						case "failure", "interval":
							status = 503
						}
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(fixture))}, nil
				})}
				s := New(opts)
				keep, play := core.WithKeptBackground(t.Context()), core.WithExplicitPlay(t.Context())
				req := ep(1000, 3, 14, 14)
				lookup := func(ctx context.Context) bool {
					m, ok, err := s.LookupCour(ctx, req)
					return ok && err == nil && m.Episode == 2
				}
				if mode == "blocked" {
					go lookup(keep)
					synctest.Wait()
					if hits.Load() == 0 {
						t.Fatal("refresh never started")
					}
					done := false
					go func() { done = lookup(play) }()
					synctest.Wait()
					if !done {
						t.Error("play waited for Keep")
					}
					close(gate)
					synctest.Wait()
					if !lookup(play) {
						t.Error("lost Play map")
					}
					return
				}
				ok := lookup(keep)
				if mode == "published" {
					before := hits.Load()
					if !ok || !lookup(play) || hits.Load() != before {
						t.Error("complete answer not shared")
					}
					saved := New(opts)
					saved.WarmTitleCache()
					if saved.idx.Load() == nil {
						t.Fatal("no durable map")
					}
					return
				}
				if _, err := os.Stat(s.cacheFilePath()); ok || s.idx.Load() != nil || !os.IsNotExist(err) {
					t.Fatal("partial publication")
				}
				if mode == "interval" {
					before := hits.Load()
					now = now.Add(opts.TTL - time.Nanosecond)
					if lookup(keep) || hits.Load() != before {
						t.Error("early Keep retry")
					}
					now = now.Add(time.Nanosecond)
					if !lookup(keep) {
						t.Error("no Keep retry")
					}
				} else if !lookup(play) {
					t.Error("Play inherited failure")
				}
			})
		})
	}
}

func TestKeepMapLifetime(t *testing.T) {
	for _, mode := range []string{"caller deadline", "caller cancelled", "fetch timeout", "disk"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				var hits atomic.Int32
				release := make(chan struct{})
				opts := Options{URL: "https://map.invalid/primary", CacheDir: dir, Timeout: 90 * time.Second}
				opts.Client = &http.Client{Transport: mapTransport(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fixture))}, nil
				})}
				req := ep(1000, 3, 14, 14)
				keep := core.WithKeptBackground(t.Context())
				if mode == "disk" {
					close(release)
					if _, ok, err := New(opts).LookupCour(t.Context(), req); !ok || err != nil {
						t.Fatal(err)
					}
					before := hits.Load()
					if _, ok, err := New(opts).LookupCour(keep, req); !ok || err != nil || hits.Load() != before {
						t.Fatal("ignored disk snapshot", err)
					}
					return
				}
				s := New(opts)
				ctx, cancel := context.WithTimeout(keep, 30*time.Second)
				defer cancel()
				go func() { _, _, _ = s.LookupCour(ctx, req) }()
				synctest.Wait()
				if hits.Load() == 0 {
					t.Fatal("refresh never started")
				}
				if mode == "caller cancelled" {
					cancel()
				} else {
					time.Sleep(40 * time.Second)
				}
				synctest.Wait()
				if mode == "fetch timeout" {
					time.Sleep(opts.Timeout)
					synctest.Wait()
					before := hits.Load()
					close(release)
					if _, ok, _ := s.LookupCour(keep, req); ok || hits.Load() != before {
						t.Fatal("own timeout must consume the interval")
					}
					return
				}
				close(release)
				synctest.Wait()
				if _, ok, err := s.LookupCour(keep, req); !ok || err != nil {
					t.Fatal("caller stopped refresh and charged interval", err)
				}
			})
		})
	}
}

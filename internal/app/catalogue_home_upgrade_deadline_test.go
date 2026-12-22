package app

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPlexHomeUpgradeDeadlineOnlyExtendsHome(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		pending    bool
		status     int
		elapsed    time.Duration
	}{
		{"pending Home", "/hubs", true, http.StatusOK, 16 * time.Second},
		{"pending promoted Home", "/hubs/promoted", true, http.StatusOK, 16 * time.Second},
		{"settled Home", "/hubs", false, http.StatusServiceUnavailable, 15 * time.Second},
		{"pending search", "/hubs/search", true, http.StatusServiceUnavailable, 15 * time.Second},
		{"pending library hubs", "/hubs/sections/1", true, http.StatusServiceUnavailable, 15 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handlerDone := make(chan struct{})
				next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					defer close(handlerDone)
					time.Sleep(16 * time.Second)
					w.WriteHeader(http.StatusOK)
				})
				handler := catalogueDeadline("plex", next, nil, nil, nil, nil, func(context.Context) bool { return tc.pending })
				response := httptest.NewRecorder()
				request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
				start := time.Now()
				handler.ServeHTTP(response, request)
				elapsed := time.Since(start)
				<-handlerDone
				if response.Code != tc.status || elapsed != tc.elapsed {
					t.Fatalf("HTTP %d in %s, want HTTP %d in %s", response.Code, elapsed, tc.status, tc.elapsed)
				}
			})
		})
	}
}

func TestPlexHomeUpgradeDeadlineCachesSlowHome(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = dir, quietLog()
	beforeUpgrade := store.WithMigrationCeiling(ctx, map[string]int{
		"availability_console_reads": 0, "availability_title_checks_retired": 0,
	})
	db, _, err := store.OpenWith(beforeUpgrade, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a := setupTestAppIn(t, dir, true, Options{
		fixtureDisableAvailability:    true,
		fixtureDisablePluginScheduler: true,
		fixtureNow:                    func() time.Time { return now },
	}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
		cfg.Frontends = map[string]config.Frontend{"plex": {Enabled: true}}
	})
	if err := store.FinishUpgradeSnapshot(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	if status := store.OnlineUpgrade(ctx, a.db); !status.Pending() {
		t.Fatalf("test needs an unfinished upgrade: %+v", status)
	}
	fixture := seedHomeVideoFlow(t, a)
	if err := a.state.Progress(ctx, fixture.viewer.ID, fixture.first, homeVideoResume, time.Hour, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := a.state.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, &core.User{ID: -1}); err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, fixture.viewer); err != nil {
		t.Fatal(err)
	}
	type slowHomeRead struct{}
	// Selectively delay the real Plex request inside the catalogue deadline.
	// The second request reads the same page through the normal public handler.
	a.frontends.control.listeners.prepareCatalogue = func(ctx context.Context) (context.Context, error) {
		if ctx.Value(slowHomeRead{}) != true {
			return ctx, nil
		}
		timer := time.NewTimer(16 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
			return ctx, nil
		case <-ctx.Done():
			return ctx, ctx.Err()
		}
	}
	read := func(slow bool) (*httptest.ResponseRecorder, bool) {
		ctx, cacheHit := perftrace.WithCacheHitTracking(context.WithValue(ctx, slowHomeRead{}, slow))
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/hubs?count=12", nil)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Plex-Token", homeVideoPlexToken)
		req.Header.Set("X-Plex-Product", "Plex Web")
		req.Header.Set("X-Plex-Client-Identifier", "upgrade-deadline-fixture")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		return w, cacheHit.Load()
	}
	first, cached := read(true)
	if first.Code != http.StatusOK || cached || first.Header().Get("X-Ether-Home-Partial") != "" ||
		!bytes.Contains(first.Body.Bytes(), []byte(fixture.movie.String())) || !bytes.Contains(first.Body.Bytes(), []byte(fixture.first.String())) {
		t.Fatalf("slow Home did not return the complete page: HTTP %d, cached=%t, headers=%v, body=%.1500s", first.Code, cached, first.Header(), first.Body)
	}
	second, cached := read(false)
	if second.Code != http.StatusOK || !cached || !bytes.Equal(first.Body.Bytes(), second.Body.Bytes()) {
		t.Fatalf("slow Home was not stored: HTTP %d, cached=%t, body=%.1500s", second.Code, cached, second.Body)
	}
	if status := store.OnlineUpgrade(ctx, a.db); !status.Pending() {
		t.Fatalf("upgrade completed during the test: %+v", status)
	}
}

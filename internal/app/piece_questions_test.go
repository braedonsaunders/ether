package app

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/mediacheck"
	"github.com/braedonsaunders/ether/internal/store"
)

// What every request asks on its way to a piece is kept with the play as well:
// while the database is away, a piece asks it nothing.
func TestAPieceAsksNothingWhileTheDatabaseIsAway(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, nil)
	if _, err := a.livetv.SaveChannel(t.Context(), livetv.Channel{ID: "news", Number: "1", Name: "News", Kind: "iptv", Enabled: true, StreamURL: "https://example.invalid/live.ts"}); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	live := surfaceLiveTV{app: a, surface: "plex"}
	requireLiveTVAvailability(t, live, owner, true)

	var play mediacheck.Play
	down, prepared := false, 0
	keeper := mediacheck.Keeper{Down: func() bool { return down }, Alone: func() bool { return true }, Now: time.Now, Window: livetv.LoginPlaceFor}
	piece := withCatalogueRevision(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !live.VisibleTo(r.Context(), owner) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}), func(ctx context.Context) (context.Context, error) {
		prepared++
		if down {
			return ctx, sql.ErrConnDone
		}
		return ctx, nil
	})
	for _, down = range []bool{false, true} {
		ctx, stats := store.WithQueryStats(t.Context())
		w := httptest.NewRecorder()
		if !keeper.Serve(piece, w, httptest.NewRequest(http.MethodGet, "/piece", nil).WithContext(ctx), &play, "grant", false) || w.Code != http.StatusOK {
			t.Fatalf("a piece got %d, the database away: %v", w.Code, down)
		}
		if down && (stats.Queries() != 0 || prepared != 1) {
			t.Fatalf("a piece asked %d questions and for the catalogue %d times while the database is away", stats.Queries(), prepared-1)
		}
	}
}

// Live TV that is taken away from a viewer is a no like any other: the answers a play
// went on with before are gone, also for a database that is away afterwards.
func TestAPieceKeepsNothingOnceLiveTVIsGone(t *testing.T) {
	a := setupTestAppConfigured(t, true, Options{}, nil)
	channel := livetv.Channel{ID: "news", Number: "1", Name: "News", Kind: "iptv", Enabled: true, StreamURL: "https://example.invalid/live.ts"}
	save := func() {
		t.Helper()
		if _, err := a.livetv.SaveChannel(t.Context(), channel); err != nil {
			t.Fatal(err)
		}
	}
	save()
	owner := &core.User{ID: 1, IsOwner: true}
	live := surfaceLiveTV{app: a, surface: "plex"}
	requireLiveTVAvailability(t, live, owner, true)
	var play mediacheck.Play
	down := false
	keeper := mediacheck.Keeper{Down: func() bool { return down }, Alone: func() bool { return true }, Now: time.Now, Window: livetv.LoginPlaceFor}
	piece := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		keeper.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !live.VisibleTo(r.Context(), owner) {
				w.WriteHeader(http.StatusNotFound)
			}
			w.WriteHeader(http.StatusOK)
		}), w, httptest.NewRequest(http.MethodGet, "/piece", nil), &play, "grant", false)
		if w.Code != want {
			t.Fatalf("a piece got %d, want %d, the database away: %v", w.Code, want, down)
		}
	}
	piece(http.StatusOK)
	channel.Enabled = false
	save()
	requireLiveTVAvailability(t, live, owner, false)
	piece(http.StatusNotFound)
	down = true
	piece(http.StatusServiceUnavailable)
}

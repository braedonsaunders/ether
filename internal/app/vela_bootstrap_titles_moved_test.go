package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// syncingExperience has a title written after the rows of each Home are read.
type syncingExperience struct {
	*surfaceExperience
	read func()
}

func (s syncingExperience) ResolveRowViews(ctx context.Context, reqs []frontend.RowViewPageRequest) ([]frontend.RowViewPage, error) {
	pages, err := s.surfaceExperience.ResolveRowViews(ctx, reqs)
	s.read()
	return pages, err
}

// A library sync writes titles without a pause, and every write can concern a
// viewer with limits. Their first Home must still open, with nothing on it that
// they may not see at that moment.
func TestVelaBootstrapOpensWhileTitlesAreWritten(t *testing.T) {
	const listed = 12
	seed := core.MovieKey(900)
	for _, tc := range []struct {
		name string
		// last runs once the third Home is built, before it is checked.
		last func(t *testing.T, a *App, viewer core.User, film func(int) core.Title)
		want int
	}{
		{"titles only", nil, http.StatusOK},
		{"a listed title goes above the limit", func(t *testing.T, a *App, _ core.User, film func(int) core.Title) {
			title := film(5)
			title.ContentRating = "R"
			if err := a.catalog.UpsertTitle(t.Context(), title, true); err != nil {
				t.Error(err)
			}
		}, http.StatusConflict},
		{"the viewer's limit goes down", func(t *testing.T, a *App, viewer core.User, _ func(int) core.Title) {
			viewer.MaxContentRating = "G"
			if err := a.users.UpdateUser(t.Context(), viewer); err != nil {
				t.Error(err)
			}
		}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestApp(t, true)
			ctx := t.Context()
			local, err := identity.NewLocal(a.db)
			if err != nil {
				t.Fatal(err)
			}
			id, err := local.CreateViewer(ctx, "kid", "password-1234")
			if err != nil {
				t.Fatal(err)
			}
			if err := a.users.RefreshViewers(ctx); err != nil {
				t.Fatal(err)
			}
			viewer, err := a.users.ActiveUser(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			viewer.MaxContentRating = "PG"
			if err := a.users.UpdateUser(ctx, *viewer); err != nil {
				t.Fatal(err)
			}
			source := *a.artwork
			source.Metadata = nil
			source.Variants = func(*core.Title, string) (*tmdb.Images, bool) { return &tmdb.Images{}, true }
			source.Images = artworkservice.NewRemoteCache(1024, &http.Client{Transport: disabledArtworkTransport{}})
			a.catalog.FreezeCacheMinute()
			film := func(n int) core.Title {
				return core.Title{Key: core.MovieKey(int64(n)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(n)}, Title: fmt.Sprintf("Film %03d", n), Year: 2000, ContentRating: "PG",
					Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute, Genres: []string{"Drama"}, Rating: 8, VoteCount: 1000, Popularity: 50, PosterPath: fmt.Sprintf("/poster%d.jpg", n), BackdropPath: fmt.Sprintf("/backdrop%d.jpg", n)}
			}
			for n := 1; n <= listed; n++ {
				if err := a.catalog.UpsertTitle(ctx, film(n), true); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := a.newSurfaceExperience("vela", source)
			if err != nil {
				t.Fatal(err)
			}
			exp := raw.(*surfaceExperience)
			libs := a.configuredLibraries()
			row := func(id, kind, name string, titles map[core.RatingKey]core.Title) frontend.Row {
				row := frontend.Row{ID: id, Kind: kind, Title: name, Purpose: frontend.RowRecommendation}
				for n := 1; n <= listed; n++ {
					title := titles[core.MovieKey(int64(n))]
					row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
				}
				return row
			}
			exp.rowViews, err = experience.NewRuntimeRowViews(experience.RuntimeRowViews{DB: a.db, Protocol: "vela", PendingWatch: a.state.PendingWatchRevision, Receipts: exp.receipts, Active: a.users.PolicyUser, CachedGet: a.catalog.CachedGet, CachedGetMany: a.catalog.CachedGetMany,
				Visibility: experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libs), Libraries: libs, Situation: situationFor, Snapshot: func(ctx context.Context, _ frontend.RowRequest, _ core.HomeSituation) ([]frontend.Row, error) {
					keys := make([]core.RatingKey, listed)
					for n := range keys {
						keys[n] = core.MovieKey(int64(n + 1))
					}
					titles, err := a.catalog.CachedGetMany(ctx, keys)
					if err != nil {
						return nil, err
					}
					return []frontend.Row{
						row("home.because."+seed.String(), "because-you-watched", "Because You Watched Secret Film", titles),
						row("home.trending", "trending", "Trending", titles),
					}, nil
				}})
			if err != nil {
				t.Fatal(err)
			}
			grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
			if err != nil {
				t.Fatal(err)
			}
			device := core.Device{ID: "sync"}
			credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
			if err != nil {
				t.Fatal(err)
			}
			images, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
			if err != nil {
				t.Fatal(err)
			}
			builds, moving := 0, true
			syncing := syncingExperience{surfaceExperience: exp, read: func() {
				if !moving {
					return
				}
				builds++
				// Its rating moves within what the viewer may see.
				written := film(1)
				written.ContentRating = []string{"G", "PG"}[(builds+1)%2]
				if err := a.catalog.UpsertTitle(ctx, written, true); err != nil {
					t.Error(err)
				}
				if builds == 3 && tc.last != nil {
					tc.last(t, a, *viewer, film)
				}
			}}
			inst, err := (vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{Experience: syncing, ImageGrants: images, Sessions: frontendtest.Sessions{},
				PageFreshness: a.browseFreshness,
				Identity: bootstrapBudgetIdentity{grants: grants, token: credential, Identity: frontendtest.Identity{ResolveDeviceFunc: func(ctx context.Context, token string, _ core.Device) (*core.User, time.Time, error) {
					v, e := grants.Resolve(ctx, "vela", token)
					return v, time.Time{}, e
				}}}})
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			open := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, "/vela/v0/bootstrap", nil)
				req.Header.Set("Authorization", "Bearer "+credential)
				req.Header.Set("X-Vela-Device-Id", device.ID)
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, req)
				return w
			}
			first := open()
			body := first.Body.String()
			if first.Code != tc.want || builds != 3 {
				t.Fatalf("status=%d, want %d; built %d times: %s", first.Code, tc.want, builds, body)
			}
			if strings.Contains(body, "Secret Film") {
				t.Fatalf("a row whose name tells of a title went out: %s", body)
			}
			if tc.want != http.StatusOK {
				if strings.Contains(body, "Film 0") {
					t.Fatalf("a refused Home carries titles: %s", body)
				}
				return
			}
			for n := 1; n <= listed; n++ {
				if !strings.Contains(body, fmt.Sprintf("Film %03d", n)) {
					t.Fatalf("Film %03d is missing: %s", n, body)
				}
			}
			// The next opening has every row again.
			moving = false
			if next := open(); next.Code != http.StatusOK || !strings.Contains(next.Body.String(), "Secret Film") {
				t.Fatalf("settled Home: %d %s", next.Code, next.Body)
			}
		})
	}
}

package vela

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

func keptHomes(i *instance) int {
	i.bootstrapMu.Lock()
	defer i.bootstrapMu.Unlock()
	kept := 0
	for _, entry := range i.bootstraps {
		if entry.payload != nil {
			kept++
		}
	}
	return kept
}

// The first opening after an update meets Ether's own work on suggestions and
// layout. A Home that is whole is sent although such content moved on during
// every assembly; a change of who may see it is refused as before.
func TestVelaBootstrapSendsAWholeHomeWhoseContentMovedOn(t *testing.T) {
	type state struct {
		revision  frontend.HomeRevision
		freshness frontend.PageFreshness
		identity  bootstrapCurrentIdentity
		live      bool
	}
	layout := func(s *state, _ int) { s.freshness.Layout++ }
	recommendations := func(s *state, _ int) { s.revision.Recommendations++ }
	marks := func(s *state, build int) { s.revision.Listing = fmt.Sprint("home-", build) }
	atLast := func(change func(*state)) func(*state, int) {
		return func(s *state, build int) {
			layout(s, build)
			if build == bootstrapAttempts {
				change(s)
			}
		}
	}
	for _, tc := range []struct {
		name string
		move func(*state, int)
		want int
	}{
		{"layout", layout, http.StatusOK},
		{"recommendations", recommendations, http.StatusOK},
		{"the viewer's own marks", marks, http.StatusOK},
		{"suggestions twice, then the layout", func(s *state, build int) {
			if build < bootstrapAttempts {
				recommendations(s, build)
			} else {
				layout(s, build)
			}
		}, http.StatusOK},
		{"everything at once", func(s *state, build int) { layout(s, build); recommendations(s, build); marks(s, build) }, http.StatusOK},
		{"policy", atLast(func(s *state) { s.revision.Policy++ }), http.StatusConflict},
		{"the viewer's rules", atLast(func(s *state) { s.revision.ViewerVisibility = "stricter" }), http.StatusConflict},
		{"the viewer's rules with their marks", func(s *state, build int) {
			marks(s, build)
			s.revision.ViewerVisibility = fmt.Sprint(build)
		}, http.StatusConflict},
		{"profile", atLast(func(s *state) { s.identity.rating = "PG" }), http.StatusConflict},
		{"grant revoked", atLast(func(s *state) { s.identity.revoked = true }), http.StatusConflict},
		{"grants", atLast(func(s *state) { s.freshness.Grants++ }), http.StatusConflict},
		{"accounts", atLast(func(s *state) { s.freshness.Accounts++ }), http.StatusConflict},
		{"libraries", atLast(func(s *state) { s.freshness.Libraries++ }), http.StatusConflict},
		{"safety", atLast(func(s *state) { s.freshness.Safety++ }), http.StatusConflict},
		{"config", atLast(func(s *state) { s.freshness.Config++ }), http.StatusConflict},
		{"Live TV", atLast(func(s *state) { s.live = !s.live }), http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &state{revision: frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}, live: true}
			builds := 0
			source := bootstrapRevisionExperience{revision: &s.revision, Experience: frontendtest.Experience{
				RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
					builds++
					tc.move(s, builds)
					return []frontend.Row{{ID: "fixture", Kind: "trending", Title: fmt.Sprintf("visit-%d.", builds)}}, nil
				},
			}}
			mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
				Identity: &s.identity, Experience: source, Sessions: frontendtest.Sessions{},
				PageFreshness: func() frontend.PageFreshness { return s.freshness },
				LiveTV:        frontendtest.LiveTV{VisibleToFunc: func(context.Context, *frontend.User) bool { return s.live }},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(context.Background()) })
			get := func() *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/vela/v0/bootstrap", nil)
				req.Header.Set("Authorization", "Bearer token")
				req.Header.Set("X-Vela-Device-Id", "device")
				w := httptest.NewRecorder()
				mounted.Handler().ServeHTTP(w, req)
				return w
			}
			first := get()
			if first.Code != tc.want {
				t.Fatalf("status=%d, want %d: %s", first.Code, tc.want, first.Body)
			}
			if tc.want != http.StatusOK {
				if strings.Contains(first.Body.String(), "visit-") || builds != bootstrapAttempts {
					t.Fatalf("refused Home after %d builds: %s", builds, first.Body)
				}
				return
			}
			if !strings.Contains(first.Body.String(), fmt.Sprintf("visit-%d.", bootstrapAttempts)) {
				t.Fatalf("answer is not the last whole Home: %s", first.Body)
			}
			if kept := keptHomes(mounted.(*instance)); kept != 0 {
				t.Fatalf("%d Homes kept although their content moved on", kept)
			}
		})
	}
}

// A Home that lacks a row because it failed does not replace an earlier whole one.
func TestVelaBootstrapPrefersAWholeHomeToANewerOneWithoutARow(t *testing.T) {
	var freshness frontend.PageFreshness
	builds := 0
	source := bootstrapRevisionExperience{revision: &frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}, Experience: frontendtest.Experience{
		RowsFunc: func(ctx context.Context, _ frontend.RowRequest) ([]frontend.Row, error) {
			builds++
			freshness.Layout++
			if builds == bootstrapAttempts {
				markBootstrapPartial(ctx)
			}
			return []frontend.Row{{ID: "fixture", Kind: "trending", Title: fmt.Sprintf("visit-%d.", builds)}}, nil
		},
	}}
	mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: &bootstrapCurrentIdentity{}, Experience: source, Sessions: frontendtest.Sessions{},
		PageFreshness: func() frontend.PageFreshness { return freshness },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mounted.Close(context.Background()) })
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/vela/v0/bootstrap", nil)
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("X-Vela-Device-Id", "device")
	w := httptest.NewRecorder()
	mounted.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "visit-2.") || builds != bootstrapAttempts {
		t.Fatalf("status=%d builds=%d, want the second Home: %s", w.Code, builds, w.Body)
	}
}

type checkedBootstrapExperience struct {
	bootstrapRevisionExperience
	check func() error
}

func (s checkedBootstrapExperience) ValidateRowViews(context.Context, []frontend.RowViewPageRequest) error {
	return s.check()
}

// Content can also move while the finished Home is checked. A row that is out
// of date for another reason is one the viewer may no longer see.
func TestVelaBootstrapTellsMovedRowsFromForbiddenOnes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		moves bool
		want  bool
	}{{"the layout moved", true, true}, {"nothing moved", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var freshness frontend.PageFreshness
			revision := frontend.HomeRevision{Viewer: "viewer", Listing: "home", Policy: 1}
			source := checkedBootstrapExperience{bootstrapRevisionExperience{revision: &revision}, func() error {
				if tc.moves {
					freshness.Layout++
				}
				return frontend.ErrRowViewStale
			}}
			mounted, err := (Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
				Identity: &bootstrapCurrentIdentity{}, Experience: source, Sessions: frontendtest.Sessions{},
				PageFreshness: func() frontend.PageFreshness { return freshness },
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = mounted.Close(context.Background()) })
			i := mounted.(*instance)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/vela/v0/bootstrap", nil)
			request.Header.Set("Authorization", "Bearer token")
			request.Header.Set("X-Vela-Device-Id", "device")
			v, token, err := i.viewer(request)
			if err != nil {
				t.Fatal(err)
			}
			moved := &movedBootstrap{out: object{"rows": []object{{"id": "wire"}}}, plain: map[string]bool{"wire": true}, access: bootstrapAccess{viewer: v, token: token, liveTV: i.liveTVAvailable(t.Context(), v), plexHomeSwitch: i.plexHomeSwitchAllowed(v), screens: i.screensGeneration()},
				entry: &bootstrapEntry{payload: []byte(`{}`), revision: revision, freshness: i.bootstrapFreshness(), expires: time.Now().Add(time.Hour), rows: []frontend.RowViewPageRequest{{ID: "row"}}}}
			if got := i.movedBootstrapBody(request, moved) != nil; got != tc.want {
				t.Fatalf("Home may go out: %v, want %v", got, tc.want)
			}
			revision.Policy++
			if i.movedBootstrapBody(request, moved) != nil {
				t.Fatal("a Home with rows that fail the check went out after titles changed")
			}
		})
	}
}

func TestRowTellsTitle(t *testing.T) {
	for _, tc := range []struct {
		key, kind string
		want      bool
	}{
		{"home.because." + core.MovieKey(4).String(), "because-you-watched", true},
		{"home.bridge.1", "taste-bridge", true},
		{"home.franchise.10", "finish-the-franchise", true},
		{"home.llm.space-films", "llm", true},
		{"home.llm.space-films", "renamed", true},
		{"home.custom." + core.MovieKey(5).String(), "renamed", true},
		{"home.trending", "trending", false},
		{"home.top10.today", "top-10-today", false},
		{"home.continue", "continue-watching", false},
		{"collection:12", "collection:12", false},
	} {
		if got := (frontend.RowView{Key: tc.key, Kind: tc.kind}).TellsTitle(); got != tc.want {
			t.Errorf("%s (%s) tells of a title: %v, want %v", tc.key, tc.kind, got, tc.want)
		}
	}
}

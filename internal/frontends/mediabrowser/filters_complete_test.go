package mediabrowser

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

// filterFacetExperience answers FilterFacets like the catalogue does on a
// large library: the series facets (content ratings and tags) are the last
// to finish. It fails a read made under a deadline, which would let the
// response drop a facet the client then never offers.
type filterFacetExperience struct {
	frontendtest.Experience
	t        *testing.T
	mu       sync.Mutex
	finished map[string]bool
	others   sync.WaitGroup
}

func (e *filterFacetExperience) FilterFacets(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, kind string) ([]frontend.FacetValue, error) {
	if _, ok := ctx.Deadline(); ok {
		e.t.Errorf("facet %s read under a deadline", kind)
	}
	values := map[string][]frontend.FacetValue{
		"genre":         {{Key: "Drama", Title: "Drama", ID: "g1", Count: 3}},
		"studio":        {{Key: "Acme", Title: "Acme", ID: "s1", Count: 2}},
		"year":          {{Key: "2001", Title: "2001", Count: 4}},
		"contentRating": {{Key: "TV-MA", Title: "TV-MA", Count: 2}, {Key: "TV-14", Title: "TV-14", Count: 1}},
		"tag":           {{Key: "Owner Pick", Title: "Owner Pick", Count: 1}},
	}[kind]
	switch kind {
	case "contentRating", "tag":
		// The series leg: counted after every other facet has answered.
		e.others.Wait()
	default:
		defer e.others.Done()
	}
	e.mu.Lock()
	e.finished[kind] = true
	e.mu.Unlock()
	return values, nil
}

// Filters lists every facet, the series' content ratings and tags included,
// however long the slowest facet takes: no request budget trims it.
func TestFiltersReturnsEveryFacet(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	for _, protocol := range []struct {
		name  string
		mount func(context.Context, frontend.Host) (frontend.Instance, error)
	}{
		{"jellyfin", (Jellyfin{MachineID: "test"}).Mount},
		{"emby", (Emby{MachineID: "test"}).Mount},
	} {
		for _, path := range []string{"/Items/Filters", "/Items/Filters2"} {
			t.Run(protocol.name+path, func(t *testing.T) {
				exp := &filterFacetExperience{t: t, finished: map[string]bool{}}
				exp.others.Add(3)
				inst, err := protocol.mount(t.Context(), frontend.Host{
					Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return viewer, nil }},
					Experience: exp,
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = inst.Close(context.Background()) })
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("X-Emby-Token", "test")
				w := httptest.NewRecorder()
				inst.Handler().ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("HTTP %d %s", w.Code, w.Body)
				}
				var got struct {
					Genres, Studios []json.RawMessage
					Tags            []string
					OfficialRatings []string
					Years           []int
				}
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if len(got.Genres) != 1 || len(got.Studios) != 1 || len(got.Years) != 1 {
					t.Fatalf("genres, studios or years missing: %s", w.Body)
				}
				if len(got.OfficialRatings) != 2 || len(got.Tags) != 1 || got.Tags[0] != "Owner Pick" {
					t.Fatalf("series content ratings or tags missing: %s", w.Body)
				}
				for _, kind := range []string{"genre", "studio", "year", "contentRating", "tag"} {
					if !exp.finished[kind] {
						t.Fatalf("facet %s was not read", kind)
					}
				}
			})
		}
	}
}

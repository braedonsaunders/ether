package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type shufflingExperience struct{ frontendtest.Experience }

func (shufflingExperience) ShufflesLibrary(_ context.Context, viewID string) bool {
	return viewID == "1"
}

// Random over a plugin library is one order the app pages through, not a
// window of its first titles.
func TestRandomBrowseShufflesAPluginLibrary(t *testing.T) {
	var asked []frontend.ItemQuery
	var scopes []string
	exp := shufflingExperience{frontendtest.Experience{
		ViewsFunc: func(context.Context, *frontend.Viewer) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", LibraryID: 1, Name: "Books", Type: "movie", KindKey: "book", PluginID: "fixture", Native: "books"}}, nil
		},
		LibraryItemsFunc: func(ctx context.Context, _ *frontend.Viewer, _ frontend.Device, _ string, q frontend.ItemQuery) (frontend.Page, error) {
			asked, scopes = append(asked, q), append(scopes, core.BrowseScope(ctx))
			return frontend.Page{Total: 100000, Items: []frontend.Title{{Key: frontend.MovieKey(1), Title: "A", Type: "movie"}}}, nil
		},
	}}
	handler := mountShuffling(t, exp)
	view, err := ids.GUID(ids.View, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, start := range []string{"0", "700"} {
		req := httptest.NewRequest(http.MethodGet, "/Items?ParentId="+view+"&SortBy=Random&Limit=100&StartIndex="+start, nil)
		req.Header.Set("X-Emby-Token", "grant")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	if len(asked) != 2 || asked[0].Sort != frontend.SortRandom || asked[1].Sort != frontend.SortRandom || asked[0].Offset != 0 || asked[1].Offset != 700 {
		t.Fatalf("asked %+v", asked)
	}
	if scopes[0] == "" || scopes[0] != scopes[1] {
		t.Fatalf("the pages are not one listing: %q", scopes)
	}
}

func mountShuffling(t *testing.T, exp frontend.Experience) http.Handler {
	t.Helper()
	ident := frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) {
		return &frontend.Viewer{ID: 1, IsOwner: true}, nil
	}}
	inst, err := (Jellyfin{MachineID: "test"}).Mount(t.Context(), frontend.Host{Identity: ident, Experience: exp})
	if err != nil {
		t.Fatal(err)
	}
	return inst.Handler()
}

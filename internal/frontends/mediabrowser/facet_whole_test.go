package mediabrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type mostUsedExperience struct{ frontendtest.Experience }

func (mostUsedExperience) LibraryFacetCollections(_ context.Context, _ *core.Viewer, _ core.Device, viewID, field, order string, page frontend.PageQuery) (frontend.FacetCollectionPage, error) {
	if viewID != "1" || field != "studio" || order != "count" || !page.NamesOnly {
		return frontend.FacetCollectionPage{}, fmt.Errorf("asked %s %s %s %+v", viewID, field, order, page)
	}
	return frontend.FacetCollectionPage{Items: []frontend.FacetCollection{{ID: "Zeta", Name: "Zeta"}, {ID: "alpha", Name: "alpha"}}, More: true}, nil
}

// Jellyfin's filter dialog asks for a library's studios with no Limit and
// lists what it gets.
func TestFacetListWithoutALimitIsWhole(t *testing.T) {
	count := 120
	exp := frontendtest.Experience{FacetsFunc: func(_ context.Context, _ *core.Viewer, _ core.Device, _, kind string) ([]core.FacetValue, error) {
		values := make([]core.FacetValue, count)
		for i := range values {
			key := fmt.Sprintf("%s %04d", kind, i)
			values[i] = core.FacetValue{ID: core.FacetID(kind, key), Key: key, Title: key}
		}
		return values, nil
	}}
	view, _ := ids.GUID(ids.View, 1)
	list := func(exp frontend.Experience, path string) (names []string, total int) {
		t.Helper()
		handler := mountFacets(t, exp)
		r := httptest.NewRequest("GET", path+"ParentId="+view, nil)
		r.Header.Set("X-Emby-Token", "grant")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var got struct {
			Items            []struct{ Name string }
			TotalRecordCount int
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
			t.Fatal(path, w.Code, err, w.Body.String())
		}
		for _, item := range got.Items {
			names = append(names, item.Name)
		}
		return names, got.TotalRecordCount
	}
	for path, want := range map[string]int{"/Studios?": 120, "/Genres?": 120, "/Studios?Limit=30&": 30, "/Persons?": 50} {
		if names, total := list(exp, path); len(names) != want || total != 120 {
			t.Fatalf("%s listed %d of %d, want %d of 120", path, len(names), total, want)
		}
	}

	// Too many to send: the ones on the most titles, by name.
	count = maxPageSize + 1
	if names, total := list(mostUsedExperience{exp}, "/Studios?"); len(names) != 2 || names[0] != "alpha" || names[1] != "Zeta" || total != count {
		t.Fatalf("listed %v of %d", names, total)
	}
	if names, _ := list(mostUsedExperience{exp}, "/Studios?StartIndex=0&Limit=2&"); len(names) != 2 || names[0] != "studio 0000" {
		t.Fatalf("a page listed %v", names)
	}
}

func mountFacets(t *testing.T, exp frontend.Experience) http.Handler {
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

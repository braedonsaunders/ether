package plex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type categoriesExperience struct {
	*kindExperience
	count int
}

func (e *categoriesExperience) Facets(context.Context, *core.Viewer, core.Device, string, string) ([]core.FacetValue, error) {
	out := make([]core.FacetValue, e.count)
	for i := range out {
		name := fmt.Sprintf("Tag %03d", i)
		out[i] = core.FacetValue{ID: name, Key: name, Title: name, Count: 1}
	}
	return out, nil
}

// Plex Web asks for the Categories tab 50 at a time and shows it as empty
// when the answer does not say how many there are.
func TestSectionCategoriesArePaged(t *testing.T) {
	srv := newTestServer(testServerDeps{Experience: &categoriesExperience{kindExperience: newKindExperience(), count: 120}})
	sec, ok := srv.sectionByID(7)
	if !ok {
		t.Fatal("expected plugin section 7")
	}
	for _, tc := range []struct {
		name          string
		pr            Request
		sub           string
		size, offset  int
		first         string
		withoutTotals bool
	}{
		{name: "first page", pr: Request{HasPage: true, Start: 0, Size: 50}, sub: "categories", size: 50, first: "Tag 000"},
		{name: "last page", pr: Request{HasPage: true, Start: 100, Size: 50}, sub: "categories", size: 20, offset: 100, first: "Tag 100"},
		{name: "past the end", pr: Request{HasPage: true, Start: 500, Size: 50}, sub: "categories", offset: 500},
		{name: "count only", pr: Request{HasPage: true, Start: 0, Size: 0}, sub: "categories"},
		{name: "not paged", sub: "categories", size: 120, first: "Tag 000"},
		{name: "filter values", pr: Request{HasPage: true, Start: 0, Size: 50}, sub: "genre", size: 120, first: "Tag 000", withoutTotals: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := tc.pr
			pr.User, pr.Format = &ownerUser, model.JSON
			req := httptest.NewRequest(http.MethodGet, "/library/sections/7/"+tc.sub, nil)
			req = req.WithContext(withRequest(req.Context(), &pr))
			rec := httptest.NewRecorder()
			srv.sectionFacet(rec, req, sec, tc.sub)
			var out struct {
				MediaContainer struct {
					Size      int  `json:"size"`
					Offset    *int `json:"offset"`
					TotalSize *int `json:"totalSize"`
					Directory []struct {
						Title string `json:"title"`
					} `json:"Directory"`
				} `json:"MediaContainer"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			mc := out.MediaContainer
			if mc.Size != tc.size || len(mc.Directory) != tc.size {
				t.Fatalf("size = %d with %d entries, want %d", mc.Size, len(mc.Directory), tc.size)
			}
			if tc.size > 0 && mc.Directory[0].Title != tc.first {
				t.Fatalf("first = %q, want %q", mc.Directory[0].Title, tc.first)
			}
			if tc.withoutTotals {
				if mc.TotalSize != nil {
					t.Fatalf("totalSize = %d on a plain filter list", *mc.TotalSize)
				}
				return
			}
			if mc.TotalSize == nil || *mc.TotalSize != 120 || mc.Offset == nil || *mc.Offset != tc.offset {
				t.Fatalf("offset, totalSize = %v, %v", mc.Offset, mc.TotalSize)
			}
		})
	}
}

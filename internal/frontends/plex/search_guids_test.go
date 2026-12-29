package plex

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
)

// An app that confirms a match by its external IDs asks for them with
// includeGuids=1. Search and the lookup by GUID answer it as the lists do.
func TestSearchListsExternalIDsWhenAsked(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.srv.setCatalog(guidCatalog{f.catalog})
	film := []string{"imdb://tt0137523", "tmdb://550"}
	show := []string{"tmdb://1396", "tvdb://81189"}
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/hubs/search?query=" + url.QueryEscape("Fjord Harbor"), film},
		{"/hubs/search?query=" + url.QueryEscape("Boundary Bay"), show},
		{"/search?query=" + url.QueryEscape("Fjord Harbor"), film},
		{"/library/search?query=" + url.QueryEscape("Fjord Harbor"), film},
		{"/library/all?type=1&guid=" + url.QueryEscape("imdb://tt0137523"), film},
	} {
		for _, asked := range []bool{false, true} {
			path := tc.path
			if asked {
				path += "&includeGuids=1"
			}
			rec := f.get(t, path, "Accept", "application/json")
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
			var body any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			got := listedGUIDs(body)
			if asked && !slices.ContainsFunc(got, func(ids []string) bool { return containsAll(ids, tc.want) }) {
				t.Errorf("%s lists %v, want one title with %v", path, got, tc.want)
			}
			if !asked && len(got) != 0 {
				t.Errorf("%s lists %v without being asked", path, got)
			}
		}
	}
}

func containsAll(ids, want []string) bool {
	return !slices.ContainsFunc(want, func(id string) bool { return !slices.Contains(ids, id) })
}

// listedGUIDs collects every Guid array of an answer.
func listedGUIDs(v any) (out [][]string) {
	switch v := v.(type) {
	case []any:
		for _, e := range v {
			out = append(out, listedGUIDs(e)...)
		}
	case map[string]any:
		if list, ok := v["Guid"].([]any); ok {
			var ids []string
			for _, e := range list {
				if m, ok := e.(map[string]any); ok {
					id, _ := m["id"].(string)
					ids = append(ids, id)
				}
			}
			out = append(out, ids)
		}
		for key, e := range v {
			if key != "Guid" {
				out = append(out, listedGUIDs(e)...)
			}
		}
	}
	return out
}

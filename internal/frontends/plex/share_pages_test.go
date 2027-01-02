package plex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

// #2048: whoever has a list of libraries doesn't see a title that a rule cannot judge.
// The query has to leave it out, so that every page but the last is as long as asked for:
// an app that copies the library asks next for as many titles as it got. The owner and a
// viewer without limits keep those titles, on pages of their own.
func TestPagesOfAShareAreFull(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	indian := core.LibraryExclusion{Name: "Country", MediaType: "mixed", Match: "all", Rules: []core.CollectionRule{{Field: "country", Op: "in", Value: json.RawMessage(`["IN"]`)}}}
	c, err := catalog.New(db, nil, config.Catalog{}, nil, catalog.WithNow(func() time.Time { return fixedNow }),
		catalog.WithLibraryPolicies(catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{indian}, ShowRules: []core.LibraryExclusion{indian}}))
	if err != nil {
		t.Fatal(err)
	}
	var everybody, limited []string
	for n := int64(1); n <= 60; n++ {
		film := core.Title{Key: core.MovieKey(n), IDs: core.IDs{TMDB: n}, Type: core.TypeMovie, Title: fmt.Sprintf("Film %02d", n), Countries: []string{"US"}, Released: fixedNow.Add(-48 * time.Hour)}
		switch {
		case n%10 == 0:
			film.Countries = []string{"IN"}
		case n%6 == 1:
			film.Countries = nil // details never fetched
		}
		if err := c.UpsertTitle(ctx, film, true); err != nil {
			t.Fatal(err)
		}
		if n%10 != 0 {
			everybody = append(everybody, film.Key.String())
			if film.Countries != nil {
				limited = append(limited, film.Key.String())
			}
		}
	}
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetCatalogPolicy(c.VisibleForViewer, c.DiscoveryVisibleForViewer)
	f := newFixture(func(d *testServerDeps) { d.Catalog = c })
	defer f.srv.Close()
	f.srv.setTestPolicy(policy)
	f.srv.testAuth().users["share"] = core.User{ID: 88, AllowedLibraries: []core.LibraryID{1, 2}}

	const size = 8
	page := func(token string, start int) (keys []string, total int) {
		t.Helper()
		rec := f.get(t, fmt.Sprintf("/library/sections/1/all?X-Plex-Container-Start=%d&X-Plex-Container-Size=%d", start, size), "Accept", "application/json", "X-Plex-Token", token)
		var body struct{ MediaContainer model.MediaContainer }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.MediaContainer.TotalSize == nil {
			t.Fatalf("%s from %d: %d %.300s", token, start, rec.Code, rec.Body)
		}
		for _, m := range body.MediaContainer.Metadata {
			keys = append(keys, m.RatingKey)
		}
		if body.MediaContainer.Size != len(keys) {
			t.Errorf("%s from %d: size %d of %d titles", token, start, body.MediaContainer.Size, len(keys))
		}
		return keys, *body.MediaContainer.TotalSize
	}
	check := func(what, token string, want []string) {
		t.Helper()
		var found []string
		for start := 0; start < len(want); start += size {
			keys, total := page(token, start)
			if total != len(want) {
				t.Errorf("%s, %s from %d: totalSize %d, want %d", what, token, start, total, len(want))
			}
			if full := min(size, len(want)-start); len(keys) != full {
				t.Errorf("%s, %s from %d: %d titles, want %d", what, token, start, len(keys), full)
			}
			found = append(found, keys...)
		}
		if !slices.Equal(found, want) {
			t.Errorf("%s, %s: %v, want %v", what, token, found, want)
		}
	}
	// Whoever comes first must not give the other their pages or their total.
	for _, round := range []string{"first", "again"} {
		check(round, ownerToken, everybody)
		check(round, "share", limited)
		check(round, friendToken, everybody)
	}

	// The owner puts one of these titles into the library in spite of the rules.
	pinned := core.MovieKey(1)
	if _, err := c.IncludeTitle(ctx, pinned); err != nil {
		t.Fatal(err)
	}
	limited = append([]string{pinned.String()}, limited...)
	check("pinned", "share", limited)
	check("pinned", ownerToken, everybody)

	// A title that only the check of each title refuses costs the page nothing either.
	refused := limited[3]
	visible := func(u *core.User, title *core.Title) bool {
		return title.Key.String() != refused && c.VisibleForViewer(u, title)
	}
	policy.SetCatalogPolicy(visible, visible)
	for start := 0; start+size < len(limited); start += size {
		keys, _ := page("share", start)
		want := slices.DeleteFunc(slices.Clone(limited[start:min(start+size+1, len(limited))]), func(key string) bool { return key == refused })
		if want = want[:min(size, len(want))]; !slices.Equal(keys, want) {
			t.Errorf("one refused, from %d: %v, want %v", start, keys, want)
		}
	}
}

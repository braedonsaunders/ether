package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// Somebody of whose name the query is only a part comes after all titles. Where
// titles fill the page nobody reads all their films to leave them out again; where
// there is room for some, only so many are looked at, and the page is the same as if
// all of them had been.
func TestPlexSearchLooksAtNobodyBehindTheEndOfThePage(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	const films, people = 34, 12
	add := func(n int, title string, cast, directors []core.Person) {
		t.Helper()
		if err := a.catalog.UpsertTitle(ctx, core.Title{Key: core.MovieKey(int64(700 + n)), Type: core.TypeMovie, Title: title, SortTitle: title, Released: released, Year: 2020,
			Popularity: float64(90 - n%90), VoteCount: 1000, Cast: cast, Directors: directors}, true); err != nil {
			t.Fatal(err)
		}
	}
	for i := range films {
		add(i, fmt.Sprintf("Star %d", i), nil, nil)
	}
	for i := range people {
		who := []core.Person{{TMDB: int64(5000 + i), Name: fmt.Sprintf("Ringo%d Starr", i)}}
		if i%4 == 1 { // a director alone
			add(100+i, fmt.Sprintf("Lake %d", i), nil, who)
			continue
		}
		add(100+i, fmt.Sprintf("Lake %d", i), who, who)
	}
	if _, err := a.catalog.StoredSearchReady(ctx); err != nil {
		t.Fatal(err)
	}
	instance, mounted := a.frontends.registry.Instance(core.Protocol("plex"))
	if !mounted {
		var err error
		if instance, err = a.frontends.registry.Mount(ctx, core.Protocol("plex")); err != nil {
			t.Fatal(err)
		}
	}
	search := func(limit int) (page []string, lookedAt int64) {
		t.Helper()
		reqCtx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		r := httptest.NewRequest("GET", fmt.Sprintf("/library/search?query=star&limit=%d", limit), nil).WithContext(reqCtx)
		r.RemoteAddr = "192.0.2.20:1234"
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "owner-token")
		r.Header.Set("X-Plex-Client-Identifier", "people")
		w := httptest.NewRecorder()
		instance.Handler().ServeHTTP(w, r)
		var body struct {
			MediaContainer struct {
				SearchResult []struct {
					Metadata  *struct{ Title string }
					Directory *struct {
						Tag, Filter string
						Count       int
					}
				}
			}
		}
		if w.Code != http.StatusOK {
			t.Fatal(w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, row := range body.MediaContainer.SearchResult {
			if row.Metadata != nil {
				page = append(page, row.Metadata.Title)
			} else if row.Directory != nil {
				page = append(page, fmt.Sprint(row.Directory.Tag, " ", row.Directory.Filter, " ", row.Directory.Count))
			}
		}
		for _, statement := range stats.Statements() {
			if strings.Contains(statement.SQL, "catalog_people pp") {
				lookedAt += statement.Rows
			}
		}
		return page, lookedAt
	}
	whole, all := search(100)
	if len(whole) < films+people || all == 0 {
		t.Fatalf("the whole answer has %d rows, %d of people", len(whole), all)
	}
	for _, limit := range []int{30, films, films + 1, films + 4, films + 11, 60} {
		page, lookedAt := search(limit)
		if want := whole[:min(limit, len(whole))]; !slices.Equal(page, want) {
			t.Errorf("limit %d: the page is\n%q, want\n%q", limit, page, want)
		}
		if limit <= films && lookedAt != 0 || limit < films+4 && lookedAt > all/2 {
			t.Errorf("limit %d: %d rows of people are read, all are %d", limit, lookedAt, all)
		}
	}
}

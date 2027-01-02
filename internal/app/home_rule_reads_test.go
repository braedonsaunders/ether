package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Hide rule that only the database can answer is asked for many titles at once.
// Home must not read it once per title, and must still leave out what it hides.
func TestPlexHomeReadsHideRulesForManyTitlesAtOnce(t *testing.T) {
	for _, size := range []int{30, 240} {
		t.Run(fmt.Sprint(size), func(t *testing.T) { checkHomeRuleReads(t, size) })
	}
}

func checkHomeRuleReads(t *testing.T, size int) {
	if dsn, ok := store.NewTestPostgresTarget(t); ok {
		t.Setenv(config.DatabaseURLEnv, dsn)
	}
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) { cfg.Catalog.TMDBDisabled = true })
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	released := time.Now().AddDate(-1, 0, 0)
	var titles []core.Title
	var films, tagged []core.RatingKey
	for id := int64(1); id <= int64(size); id++ {
		film := folderFilm(id)
		film.Released, film.Popularity = released.Add(time.Duration(id)*time.Hour), float64(id)
		// Every third film is hidden by its rating, every third by the owner's tag.
		switch id % 3 {
		case 0:
			film.Title, film.Rating = fmt.Sprintf("Hidden by rating %d", id), 9.5
		case 1:
			film.Title = fmt.Sprintf("Hidden by tag %d", id)
			tagged = append(tagged, film.Key)
		}
		titles = append(titles, film)
		films = append(films, film.Key)
	}
	if err := a.catalog.UpsertDetailedTitles(ctx, titles); err != nil {
		t.Fatal(err)
	}
	watched := append([]core.RatingKey(nil), films[:size/2]...)
	for id := int64(1000); id < 1000+int64(size/10); id++ {
		show, episode := storeFolderShow(t, a, id)
		titles, watched = append(titles, show), append(watched, episode)
	}
	if _, err := a.catalog.BulkTags(ctx, tagged, []string{"secret"}, nil); err != nil {
		t.Fatal(err)
	}
	importFolderCollection(t, a, owner.ID, titles)
	saveToWatchlist(t, a, owner.ID, titles)
	watchFolderTitles(t, a, owner.ID, watched...)
	hide := func(name, field, value string) core.LibraryExclusion {
		return core.LibraryExclusion{Name: name, Action: "hide", MediaType: "movie", Match: "all",
			Rules: []core.CollectionRule{{Field: field, Op: "is", Value: json.RawMessage(value)}}}
	}
	if err := a.catalog.SetLibraryPolicies(ctx, catalog.LibraryPolicies{MovieRules: []core.LibraryExclusion{
		hide("Best", "browse:minRating", `9`), hide("Secret", core.RuleFieldTag, `"secret"`),
	}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/hubs/promoted", "/hubs", "/hubs/promoted?contentDirectoryID=1,2"} {
		qctx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(qctx)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, `"Film `) {
			t.Fatalf("%s: %d %s", path, w.Code, body)
		}
		if at := strings.Index(body, "Hidden by "); at >= 0 {
			t.Fatalf("%s shows a hidden title: %.80s", path, body[at:])
		}
		var one, many int64
		for _, s := range stats.Statements() {
			switch {
			case strings.HasPrefix(s.SQL, "SELECT COUNT(*) FROM catalog_titles t WHERE t.key=?"):
				one += s.Count
			case strings.Contains(s.SQL, "SELECT t.key FROM keys CROSS JOIN catalog_titles t"),
				strings.Contains(s.SQL, "(SELECT t.key FROM catalog_titles t WHERE t.key=keys.key"):
				many += s.Count
			}
		}
		t.Logf("%s: %d statements, %d rule reads for one title, %d for many", path, stats.Queries(), one, many)
		// Two conditions, each asked a few times as the screen is put together.
		// Never once per title, however many there are.
		if one+many > 40 || many == 0 {
			t.Errorf("%s: %d rule reads for one title and %d for many", path, one, many)
		}
	}
}

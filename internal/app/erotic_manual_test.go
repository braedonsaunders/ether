package app

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// The owner finds and attaches a softcore film by hand with the switch off.
func TestEroticAddByHand(t *testing.T) {
	const film = `{"id":888,"title":"SorrelQuartz","release_date":"2001-04-10","softcore":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/movie":
			_, _ = io.WriteString(w, `{"page":1,"total_pages":1,"total_results":1,"results":[`+film+`]}`)
		case "/movie/888":
			_, _ = io.WriteString(w, film)
		default:
			_, _ = io.WriteString(w, `{"genres":[]}`)
		}
	}))
	defer srv.Close()
	client := tmdb.New("fixture", slog.Default(), tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	defer client.Close()
	cat, err := catalog.New(store.OpenTest(t), client, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, catalog: cat, metadataSources: cat.MetadataSources(), log: quietLog()}
	found, err := a.SearchMetadataMatches(t.Context(), core.MetadataTMDB, core.MetadataSearch{Title: "SorrelQuartz", Type: core.TypeMovie})
	if err != nil || len(found) != 1 {
		t.Fatalf("found %d err %v", len(found), err)
	}
	// The suggestion for a title added by hand with its TMDB number.
	byID, err := a.ManualTitleSuggestions(t.Context(), core.Title{Type: core.TypeMovie, Title: "SorrelQuartz", IDs: core.IDs{TMDB: 888}})
	if err != nil || len(byID) != 1 {
		t.Fatalf("by id: found %d err %v", len(byID), err)
	}
	if _, err := a.AttachFileMatch(t.Context(), found[0].Ref, core.ManualTitleSource{}); err != nil {
		t.Fatal(err)
	}
}

// Deleting the only library that holds an erotic film hides it.
func TestEroticDeletedLibrary(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	key, yes := core.MovieKey(101), true
	if err := a.catalog.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: "LarchQuartz", Released: time.Unix(1e9, 0)}, true); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Create(ctx, "Own films", core.TypeMovie, nil, "show", core.Presentations{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO local_roots(id,library_id,path,created_at,updated_at) VALUES(901,` + strconv.FormatInt(int64(lib.ID), 10) + `,'/films',1,1)`,
		`INSERT INTO local_files(id,root_id,relpath,match_state,title_key,created_at,updated_at) VALUES(901,901,'film','matched',` + strconv.FormatInt(int64(key), 10) + `,1,1)`,
	} {
		if _, err := a.db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	hidden := func() (n int) {
		if idle := a.catalog.BackgroundIdle(); idle != nil {
			<-idle
		}
		if err := a.db.QueryRowContext(ctx, `SELECT adult FROM catalog_titles WHERE key=?`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a.catalog.TMDBHidden(tmdb.Background(ctx), key, false, &yes)
	if hidden() != 0 {
		t.Fatal("hidden while its library holds it")
	}
	w := httptest.NewRecorder()
	(&librariesConsole{app: a}).handler().ServeHTTP(w, httptest.NewRequest("DELETE", "/"+strconv.FormatInt(int64(lib.ID), 10), nil))
	if w.Code != 204 {
		t.Fatalf("delete %d %s", w.Code, w.Body)
	}
	if hidden() != 1 {
		t.Fatal("still shown after its library was deleted")
	}
}

// Metadata, Add title with no library, then Fix match: the film stays visible.
func TestEroticManualMatchStaysVisible(t *testing.T) {
	const film = `{"id":888,"title":"SorrelQuartz","release_date":"2001-04-10","softcore":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movie/888" {
			_, _ = io.WriteString(w, film)
			return
		}
		_, _ = io.WriteString(w, `{"genres":[]}`)
	}))
	defer srv.Close()
	client := tmdb.New("fixture", slog.Default(), tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	defer client.Close()
	a := setupTestApp(t, true)
	a.catalog.SetTMDB(client)
	ctx := t.Context()
	manual, err := a.CreateManualTitle(ctx, catalog.ManualTitleInput{Type: "movie", Title: "SorrelQuartz"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	to, err := a.ApplyTitleMatch(ctx, manual.Key, core.ProviderRef{Source: core.MetadataTMDB, ID: "888", Type: core.TypeMovie})
	if err != nil {
		t.Fatal(err)
	}
	if idle := a.catalog.BackgroundIdle(); idle != nil {
		<-idle
	}
	if got, err := a.catalog.StoredTitle(ctx, to); err != nil || got.Adult {
		t.Fatalf("the matched film is hidden: %v %v", got, err)
	}
}

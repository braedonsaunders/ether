package collections_test

import (
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// Radarr and Sonarr name titles the owner keeps: an import brings in a softcore
// one with the switch off.
func TestEroticArrImport(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movie/888" {
			_, _ = io.WriteString(w, `{"id":888,"title":"SorrelQuartz","release_date":"2001-04-10","softcore":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"genres":[]}`)
	}))
	defer srv.Close()
	client := tmdb.New("fixture", slog.Default(), tmdb.WithBaseURL(srv.URL), tmdb.WithRateLimit(100000, 100000), tmdb.WithMaxRetries(0))
	defer client.Close()
	e := newEnv(t, withCatalogClient(client), withOpts(collections.WithTMDB(client)))
	// Who keeps a title is asked of the local files too, as on a server.
	if _, err := localmedia.New(e.db.(*sql.DB), localmedia.Options{}); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.ResolveArrItems(e.ctx, config.ArrIntegration{Kind: "radarr"}, []collections.ArrItem{{ID: 1, TMDB: 888}})
	if err != nil || len(res.Titles) != 1 {
		t.Fatalf("imported %d err %v", len(res.Titles), err)
	}
}

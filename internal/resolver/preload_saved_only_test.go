package resolver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// A preload's resolve asks no indexer and downloads nothing. With nothing
// saved it says so, which the Cache page shows as its own reason.
func TestPreloadResolveWithNothingSaved(t *testing.T) {
	var searches, grabs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nzb" {
			grabs.Add(1)
			return
		}
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps><searching><search available="yes" supportedParams="q"/><movie-search available="yes" supportedParams="q,imdbid,tmdbid"/></searching><categories><category id="2000" name="Movies"/></categories></caps>`)
			return
		}
		searches.Add(1)
		fmt.Fprintf(w, `<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><item><title>The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-KEYA</title><guid>a</guid><link>http://%s/nzb?id=a</link><newznab:attr name="size" value="2500000000"/><newznab:attr name="category" value="2000"/></item></channel></rss>`, r.Host)
	}))
	defer server.Close()
	indexers := newznab.NewManager(nil, []config.Indexer{{ID: "fixture", Name: "fixture", URL: server.URL, APIKey: "k", Enabled: true}},
		newznab.Options{HTTPClient: server.Client()})
	defer indexers.Close()
	svc := New(indexers, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
	defer svc.Close()
	// The context cachefill resolves with.
	preload := func() context.Context {
		return core.WithSpeculativeGrabs(core.WithUnattendedSearch(core.WithIndexerPurpose(core.WithUnattendedMedia(t.Context()), core.IndexerPurposeWarmup)))
	}
	req := core.ResolveRequest{Title: matrixTitle(), Client: core.ClientCaps{ClientID: "ether-managed-cache", NoDeviceFit: true}}
	expect := func(state string, asked int32) {
		t.Helper()
		if _, err := svc.Resolve(preload(), req); !errors.Is(err, core.ErrForegroundOnly) {
			t.Fatalf("%s: err = %v", state, err)
		}
		if searches.Load() != asked || grabs.Load() != 0 {
			t.Fatalf("%s: %d searches and %d downloads", state, searches.Load(), grabs.Load())
		}
	}
	expect("never searched", 0)
	if _, err := svc.SearchReleases(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeConsole), matrixTitle(), SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	expect("searched, nothing downloaded", searches.Load())
}

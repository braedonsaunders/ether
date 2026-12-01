package newznab

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	privHashShared = "1111111111111111111111111111111111111111"
	privHashOther  = "2222222222222222222222222222222222222222"
)

func torrentItem(title, guid, hash string, private bool) string {
	priv := "0"
	if private {
		priv = "1"
	}
	return fmt.Sprintf(`<item><title>%s</title><guid>%s</guid><link>magnet:?xt=urn:btih:%s</link><torznab:attr name="infohash" value="%s"/><torznab:attr name="private" value="%s"/></item>`, title, guid, hash, hash, priv)
}

// A search's private copies count for its ask, live and when the answer
// comes from the result cache, in memory or in the database.
func TestSearchKeepsPrivateHashes(t *testing.T) {
	for _, withDB := range []bool{false, true} {
		ctx := context.Background()
		var db *sql.DB
		if withDB {
			var err error
			if db, err = store.OpenMemory(ctx); err != nil {
				t.Fatal(err)
			}
			defer db.Close()
		}
		var searches atomic.Int32
		srv := httptest.NewServer(newznabSearchHandler(func(w http.ResponseWriter, r *http.Request) {
			searches.Add(1)
			fmt.Fprint(w, rssEnvelope(
				torrentItem("Film.2024.1080p.WEB-DL-PRIV", "p", privHashShared, true),
				torrentItem("Film.2024.1080p.WEB-DL-GRP", "s", privHashShared, false),
				torrentItem("Film.2024.720p.WEB-DL-GRP", "o", privHashOther, false),
			))
		}))
		defer srv.Close()
		cfg := testConfig(srv.URL)
		cfg.Protocol = "torrent"
		req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2024}
		c := New(cfg, db, Options{})
		for i, answer := range []string{"live", "cache"} {
			if withDB && i > 0 {
				c = New(cfg, db, Options{}) // a restart reads the stored row
			}
			gctx, gather, _ := core.WithSearchGather(ctx)
			before := searches.Load()
			rs, err := c.Search(gctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if (answer == "cache") != (searches.Load() == before) {
				t.Fatalf("db %v: %s answer made %d requests", withDB, answer, searches.Load()-before)
			}
			if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
				t.Fatalf("db %v, %s: private hashes %v (results %v), want the private copy's", withDB, answer, got, rs)
			}
		}
	}
}

// Cached results keep the private copies a de-duplication dropped from
// them, in memory and in the database, and a row stored before they were
// kept (format 2) is a miss.
func TestCachedResultsKeepDroppedPrivateHashes(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, sdb := range map[string]*sql.DB{"memory": nil, "database": db} {
		c := New(testConfig("https://x"), sdb, Options{})
		putCtx, _ := core.WithPrivateHashes(ctx)
		core.NotePrivateHashes(putCtx, []string{privHashShared})
		c.cachePut(putCtx, "k", []core.Release{{ID: "public", Protocol: core.ProtocolTorrent, InfoHash: privHashShared}})
		getCtx, gather, _ := core.WithSearchGather(ctx)
		if _, ok := c.cacheGet(getCtx, "k"); !ok {
			t.Fatalf("%s: cache miss", name)
		}
		if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
			t.Fatalf("%s: private hashes %v after a cached read", name, got)
		}
	}
	if _, err := db.Exec(`INSERT INTO newznab_cache(cache_key, indexer_id, results, expires_at) VALUES('old','idx1',?,9999999999)`,
		`{"identity":"`+searchIdentity(testConfig("https://x"))+`","format":2,"releases":[{"id":"public"}]}`); err != nil {
		t.Fatal(err)
	}
	if _, ok := New(testConfig("https://x"), db, Options{}).cacheGet(ctx, "old"); ok {
		t.Fatal("a format 2 row was accepted")
	}
}

// A search that joins another's indexer request gets the private copies
// the leader's request saw.
func TestSearchFlightFollowerSharesPrivateHashes(t *testing.T) {
	var g searchFlights
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	leaderCtx, leaderGather, _ := core.WithSearchGather(t.Context())
	go func() {
		defer close(done)
		_, _ = g.run(leaderCtx, "k", nil, func(ctx context.Context) ([]core.Release, error) {
			close(started)
			<-release
			core.NotePrivateHashes(ctx, []string{privHashShared})
			return []core.Release{{ID: "leader"}}, nil
		})
	}()
	<-started
	wc := &waitingCtx{Context: t.Context(), waiting: make(chan struct{})}
	followerCtx, followerGather, _ := core.WithSearchGather(wc)
	got := make(chan []core.Release, 1)
	go func() {
		out, _ := g.run(followerCtx, "k", nil, func(context.Context) ([]core.Release, error) {
			return []core.Release{{ID: "own"}}, nil
		})
		got <- out
	}()
	<-wc.waiting
	close(release)
	<-done
	if out := <-got; len(out) != 1 || out[0].ID != "leader" {
		t.Fatalf("follower got %v, want the shared releases", out)
	}
	for name, gather := range map[string]*core.SearchGather{"leader": leaderGather, "follower": followerGather} {
		if got := gather.PrivateHashes(); !slices.Equal(got, []string{privHashShared}) {
			t.Fatalf("%s private hashes %v", name, got)
		}
	}
}

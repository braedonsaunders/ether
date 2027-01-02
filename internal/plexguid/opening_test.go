package plexguid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func openingUpstream(t *testing.T, hold <-chan struct{}, matches, record *atomic.Int32) *httptest.Server {
	const guid = "plex://movie/5d7768265af944001f1f6976"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold != nil {
			<-hold
		}
		if strings.HasSuffix(r.URL.Path, "/matches") {
			matches.Add(1)
		} else {
			record.Add(1)
		}
		fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"guid":%q,"type":"movie","title":"Fight Club","year":1999,"Guid":[{"id":"tmdb://550"}]}]}}`, guid)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Everybody who needs a title's identity waits for the same lookup, and its
// record is handed on once.
func TestOneLookupForEverybody(t *testing.T) {
	db := store.OpenTest(t)
	k := core.MovieKey(550)
	seedCatalogTitle(t, db, k, "movie", "Fight Club", 1999)
	var matches, record, kept atomic.Int32
	hold := make(chan struct{})
	upstream := openingUpstream(t, hold, &matches, &record)
	s := New(db, Options{BaseURL: upstream.URL, Token: func() string { return "fixture" }, Background: true,
		Record: func(context.Context, core.RatingKey, string, json.RawMessage) { kept.Add(1) }})
	defer s.Close()

	opened := s.BeginOpen(t.Context(), k)
	s.Schedule(k)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if guid, err := s.Resolve(t.Context(), k); err != nil || guid == "" {
				t.Errorf("Resolve = %q, %v", guid, err)
			}
		})
	}
	close(hold)
	wg.Wait()
	<-opened
	s.Wait()
	if matches.Load() != 1 || record.Load() != 1 || kept.Load() != 1 {
		t.Errorf("matches %d, records %d, handed on %d, want 1 each", matches.Load(), record.Load(), kept.Load())
	}
	if _, ok := s.CachedCredits(t.Context(), k, s.Cached(t.Context(), k)); !ok {
		t.Error("the credits of the record weren't stored")
	}
	if s.BeginOpen(t.Context(), k) != nil {
		t.Error("there was something left to wait for")
	}
}

// A title whose details aren't stored yet has no year to prove a match by.
// That isn't kept as Plex's answer.
func TestLookupBeforeTheDetailsIsNoAnswer(t *testing.T) {
	db := store.OpenTest(t)
	k := core.MovieKey(550)
	seedCatalogTitle(t, db, k, "movie", "Fight Club", 0)
	if _, err := db.Exec(`UPDATE catalog_titles SET detail_at=0 WHERE key=?`, int64(k)); err != nil {
		t.Fatal(err)
	}
	var matches, record atomic.Int32
	upstream := openingUpstream(t, nil, &matches, &record)
	ensured := core.ErrDetailPending
	s := New(db, Options{BaseURL: upstream.URL, Token: func() string { return "fixture" },
		EnsureTitle: func(context.Context, core.RatingKey) error { return ensured }})
	defer s.Close()
	if s.BeginOpen(t.Context(), k) != nil {
		t.Error("a page would wait for the catalogue")
	}
	if guid, err := s.Resolve(t.Context(), k); err == nil || guid != "" {
		t.Fatalf("Resolve = %q, %v before the details", guid, err)
	}
	ensured = nil
	if _, err := s.Resolve(t.Context(), k); !errors.Is(err, errUndated) {
		t.Fatalf("Resolve without a year = %v", err)
	}
	if _, err := db.Exec(`UPDATE catalog_titles SET year=1999,detail_at=1000 WHERE key=?`, int64(k)); err != nil {
		t.Fatal(err)
	}
	if guid, err := s.Resolve(t.Context(), k); err != nil || guid == "" {
		t.Fatalf("Resolve = %q, %v once the details are stored", guid, err)
	}
}

// An answer that proves nothing is not waited for again, by no page of the
// title or of its episodes. Who needs the identity still gets Plex asked, and
// an identity that was proven stays.
func TestUnusableAnswerIsWaitedForOnce(t *testing.T) {
	const show = "5d9c086fe9d5a1001f4e6a01"
	var asked atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		row := fmt.Sprintf(`{"guid":"plex://show/%s","type":"show","title":"Boundary Bay","year":2008,"Guid":[{"id":"tmdb://1396"}]}`, show)
		if strings.HasSuffix(r.URL.Path, "/children") {
			season := `{"guid":"plex://season/602e67d61d3358002c411c01","type":"season","index":1}`
			row = season + "," + season
		}
		fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[%s]}}`, row)
	}))
	defer upstream.Close()
	db := store.OpenTest(t)
	seedCatalogTitle(t, db, core.ShowKey(1396), "show", "Boundary Bay", 2008)
	s := New(db, Options{BaseURL: upstream.URL, Token: func() string { return "fixture" }})
	defer s.Close()

	for _, k := range []core.RatingKey{core.SeasonKey(1396, 1), core.EpisodeKey(1396, 1, 1)} {
		opened := s.BeginOpen(t.Context(), k)
		if opened == nil {
			t.Fatalf("%v: the first page doesn't wait", k)
		}
		<-opened
		if s.BeginOpen(t.Context(), k) != nil {
			t.Errorf("%v: the second page waits again", k)
		}
		before := asked.Load()
		if _, err := s.Resolve(t.Context(), k); err == nil || asked.Load() == before {
			t.Errorf("%v: Resolve = %v after %d requests, want Plex asked again", k, err, asked.Load()-before)
		}
	}
	s.noteUnusable(t.Context(), core.ShowKey(1396))
	if s.Cached(t.Context(), core.ShowKey(1396)) == "" {
		t.Error("the proven identity of the series is gone")
	}
}

package ratings

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAwardIsReadFromTheRatingAnswer(t *testing.T) {
	for line, want := range map[string]string{
		"Won 6 Oscars. 175 wins & 296 nominations total": AwardOscarWinner,
		"Nominated for 1 Oscar. 12 wins":                 AwardOscarNominee,
		"Nominated for 8 Primetime Emmys. 20 wins":       AwardEmmyNominee,
		"Won 1 Golden Globe. 3 wins & 9 nominations":     AwardGlobeWinner,
		"Won 2 BAFTA Film Awards. 10 wins":               "",
		"12 wins & 40 nominations":                       "",
		"N/A":                                            "",
	} {
		if got := omdbAward([]byte(`{"Response":"True","Awards":"` + line + `"}`)); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
	if got := mdblistAward([]byte(`{"keywords":[{"name":"best-picture-nominee"},{"name":"space-opera"},"best-picture-winner"]}`)); got != AwardOscarWinner {
		t.Errorf("MDBList: %q", got)
	}

	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		_, _ = w.Write([]byte(`{"Response":"True","Awards":"Won 2 Oscars. 9 wins","Ratings":[{"Source":"Internet Movie Database","Value":"8/10"}]}`))
	}))
	defer srv.Close()
	s := New(db, Options{OMDbBaseURL: srv.URL, Client: srv.Client()})
	if err := s.SaveSettings(ctx, Settings{Enabled: true, Provider: "omdb", APIKey: "k", Audience: "imdb", CacheHours: 1}); err != nil {
		t.Fatal(err)
	}
	seen := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000001"}}
	unseen := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0000002"}}
	if _, err := s.Refresh(ctx, &seen); err != nil {
		t.Fatal(err)
	}
	got := s.Awards(ctx, []core.Title{seen, unseen})
	if len(got) != 1 || got[seen.Key] != AwardOscarWinner || asked != 1 {
		t.Fatalf("awards = %v after %d requests", got, asked)
	}
}

func TestVisibleAwardsFillOldAnswersAndRespectTheProviderPause(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC)
	calls := 0
	response := `{"Response":"False","Error":"Request limit reached!"}`
	s := New(db, Options{Now: func() time.Time { return now }, Client: &http.Client{
		Transport: quotaTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
		}),
	}})
	cfg := Settings{Enabled: true, Provider: "omdb", APIKey: "k", Audience: "imdb", CacheHours: 168}
	if err := s.SaveSettings(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.ShowKey(1), Type: core.TypeShow, IDs: core.IDs{IMDB: "tt0000001"}}
	source := sourceOf(&title)
	updated := now.Add(-time.Hour).Unix()
	old := cacheEntry{Source: &source, Badges: []Badge{{Source: "imdb", Value: 8, Scale: 10}}, Award: AwardEmmyNominee}
	if _, err := s.writeCache(ctx, title.Key, cacheProvider(cfg), cacheRow{}, old, updated); err != nil {
		t.Fatal(err)
	}
	needs := func(title core.Title) bool { return s.NeedsPosterAward(s.WithPage(ctx, []core.Title{title}), &title) }
	if !needs(title) || s.NeedsPosterLookup(s.WithPage(ctx, []core.Title{title}), &title, nil) {
		t.Fatal("the old answer should be due for awards only")
	}
	for range 2 {
		if !s.QueueVisibleAward(title) || len(s.awardQueue) != 1 {
			t.Fatal("the same card did not share one queue slot")
		}
	}
	pending := <-s.awardQueue
	until, paused := s.runQueuedAward(ctx, pending)
	if !paused || !until.After(now) || calls != 1 || s.Awards(ctx, []core.Title{title})[title.Key] != AwardEmmyNominee {
		t.Fatalf("quota pause: until %v, paused %t, calls %d", until, paused, calls)
	}
	if _, paused = s.runQueuedAward(ctx, pending); !paused || calls != 1 {
		t.Fatal("a paused provider received another request")
	}
	now = until
	response = `{"Response":"True","Awards":"Won 2 Primetime Emmys","Ratings":[{"Source":"Internet Movie Database","Value":"4/10"}]}`
	if _, paused = s.runQueuedAward(ctx, pending); paused || calls != 2 {
		t.Fatalf("awards did not resume: paused %t, calls %d", paused, calls)
	}
	row, err := s.readCache(ctx, title.Key, cacheProvider(cfg))
	if err != nil || row.updated != updated || len(row.entry.Badges) != 1 || row.entry.Badges[0].Value != 8 ||
		s.Awards(ctx, []core.Title{title})[title.Key] != AwardEmmyWinner || needs(title) {
		t.Fatalf("award should update without changing the score: %+v, %v", row, err)
	}
	// A kept screen may offer the card again with its earlier view of the cache.
	if !s.QueueVisibleAward(title) {
		t.Fatal("expected the stale screen to be checked by the worker")
	}
	s.runQueuedAward(ctx, <-s.awardQueue)
	if calls != 2 {
		t.Fatal("the award was fetched a second time")
	}

	title.Key = core.ShowKey(2)
	response = `{"Response":"True","Awards":"N/A"}`
	if !needs(title) || !s.QueueVisibleAward(title) {
		t.Fatal("a title without an answer did not qualify")
	}
	s.runQueuedAward(ctx, <-s.awardQueue)
	if needs(title) || calls != 3 {
		t.Fatalf("an answer without awards should count: calls %d", calls)
	}
}

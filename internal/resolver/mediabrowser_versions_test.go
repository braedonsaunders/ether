package resolver

import (
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediaBrowserFirstMenuFromStoredReleases(t *testing.T) {
	db := store.OpenTest(t)
	cfg := testCfg()
	cfg.Resolver.OfferHigherVersions = true
	cfg.Resolver.SameQualityAlternatives = 1
	title := matrixTitle()
	ctx := core.WithColdDetail(core.WithLocalResponse(t.Context()), title.Key)
	req := core.ResolveRequest{Title: title, Client: protocolCaps("jellyfin"), User: &core.User{ID: 7}}
	indexer := &fakeIndexer{releases: variantReleases()}
	clock := &setClock{}
	clock.advance(time.Since(clock.now()))
	open := func() *Service {
		s := New(indexer, fakeHealth{}, db, cfg, Options{Now: clock.now})
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	list := func(s *Service) []string {
		t.Helper()
		menu, err := s.Variants(ctx, req, core.MaxVariants)
		if err != nil || len(menu) == 0 || !menu[0].Auto {
			t.Fatalf("menu = %+v, %v", menu, err)
		}
		return versionRows(menu)
	}

	s := open()
	query := s.titleSearchRequest(title)
	s.storeSearchCache(query, s.normalizeSearchResults(query, variantReleases()))
	want := list(s)
	if len(want) < 2 {
		t.Fatalf("cached search offered %v", want)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open()
	if _, ok := s.searchEntry(searchCacheKey(s.titleSearchRequest(title))); ok {
		t.Fatal("restart retained the in-memory search")
	}
	if _, err := s.VersionSlots(ctx, req, core.MaxVariants, false); err != nil {
		t.Fatal(err)
	}
	if sets, _ := heldReleases(s); sets != 0 {
		t.Fatal("a list read loaded the stored set")
	}
	check := func(state string) {
		t.Helper()
		if got := list(s); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", state, got, want)
		}
	}
	check("first page after restart")
	clock.advance(time.Hour)
	check("expired menu")
	req.Client.ClientID = "other"
	check("another device")
	req.Client = protocolCaps("emby")
	check("other surface")
	s.storeSearchCacheEntry(searchCacheEntry{req: query, results: normalizedRows(query, variantReleases()[:1]), incomplete: true}, nil)
	req.Client.ClientID = "partial"
	check("partial search")
	s.storeSearchCache(query, nil)
	req.Client.ClientID = "empty"
	check("empty refill")
	if n := indexer.searches.Load(); n != 0 {
		t.Fatalf("menu made %d searches", n)
	}
}

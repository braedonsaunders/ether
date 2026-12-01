package resolver

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

const (
	hintHashShared = "1111111111111111111111111111111111111111"
	hintHashPublic = "2222222222222222222222222222222222222222"
)

// aliasIndexer answers the canonical query and the alias-only query with
// different releases, as indexers do for a show released under another
// numbering.
type aliasIndexer struct {
	mu        sync.Mutex
	canonical []core.Release
	alias     []core.Release
	searches  int
	aliased   bool
}

func (a *aliasIndexer) Name() string { return "alias" }
func (a *aliasIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.searches++
	if req.ReleaseAliasesOnly {
		a.aliased = true
		return slices.Clone(a.alias), nil
	}
	return slices.Clone(a.canonical), nil
}
func (a *aliasIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) { return nil, nil }

// searchHinter records the search-time asks; Play's ask is off. With
// reserve, a title asked about is not ready again, as the plugin side's
// 30-minute reservation has it. settle waits for the asks in the
// background.
type searchHinter struct {
	mu      sync.Mutex
	keys    []string
	asked   [][]string
	reserve bool
	settle  func()
}

func (h *searchHinter) Enabled() bool { return false }
func (h *searchHinter) CacheHints(context.Context, []debrid.CacheHintCandidate, func(map[string][]string)) {
}
func (h *searchHinter) SearchReady(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.reserve || !slices.Contains(h.keys, key)
}
func (h *searchHinter) SearchCacheHints(_ context.Context, key string, cands []debrid.CacheHintCandidate, _ func(map[string][]string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var hashes []string
	for _, c := range cands {
		hashes = append(hashes, c.InfoHash)
	}
	h.keys = append(h.keys, key)
	h.asked = append(h.asked, hashes)
}

func (h *searchHinter) calls() [][]string {
	if h.settle != nil {
		h.settle()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked)
}

func hintTorrent(id, name, hash string, private bool) core.Release {
	return core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, InfoHash: hash, Private: private, Size: 2 << 30, IndexerID: "idx"}
}

// newHintSearchService is a resolver over the debrid indexer with one
// enabled provider and a search-time cache-hint source, for a show whose
// episode S01E28 is released as S02E01.
func newHintSearchService(t *testing.T, inner core.Indexer) (*Service, *searchHinter) {
	t.Helper()
	hinter := &searchHinter{}
	return newHintSearchServiceWith(t, inner, hinter), hinter
}

// newHintSearchServiceWith is newHintSearchService with hinter attached,
// none when nil. A *searchHinter's calls wait for the asks in the
// background.
func newHintSearchServiceWith(t *testing.T, inner core.Indexer, hinter debrid.CacheHinter) *Service {
	t.Helper()
	cfg := testCfg()
	cfg.Debrid = config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}
	rd := &realDebridLike{inAcct: map[string]string{}}
	dsvc := debrid.NewService(cfg.Debrid, debrid.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) { return rd, nil }})
	dsvc.SetCacheHinter(hinter)
	t.Cleanup(dsvc.Close)
	if h, ok := hinter.(*searchHinter); ok {
		h.settle = dsvc.WaitSearchCacheHints
	}
	svc := New(debrid.NewIndexer(inner, dsvc), nil, nil, cfg, Options{EpisodeNumbering: func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
		return core.ReleaseNumbering{Aliases: []core.EpisodeNumber{{Season: 2, Episode: 1}}}, nil
	}})
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func hintSearchTitle() *core.Title {
	return &core.Title{Key: core.EpisodeKey(10, 1, 28), Type: core.TypeEpisode, ShowKey: core.ShowKey(10), ShowTitle: "Show", Season: 1, Episode: 28, ShowIDs: core.IDs{TMDB: 10, TVDB: 777}}
}

// The documented boundary of the privacy rule: the ask omits a hash with a
// private copy among the completed results it is handed, but a private
// alias copy the resolver's alias de-duplication dropped before then is not
// among them, so its public twin is sent, as at Play. The canonical and
// alias queries are one logical search and ask once.
func TestSearchCacheHintsPrivateDuplicateDroppedUpstreamIsSent(t *testing.T) {
	inner := &aliasIndexer{
		canonical: []core.Release{
			hintTorrent("shared-public", "Show.1080p.WEB-DL-GRP", hintHashShared, false),
			hintTorrent("other-public", "Show.720p.HDTV-GRP", hintHashPublic, false),
		},
		alias: []core.Release{hintTorrent("shared-private", "Show.S02E01.1080p.WEB-DL-PRIV", hintHashShared, true)},
	}
	svc, hinter := newHintSearchService(t, inner)
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 10*time.Second)
	defer cancel()
	req := svc.searchRequest(ctx, hintSearchTitle())
	results, _, err := svc.searchWithNumbering(ctx, &req, true)
	if err != nil {
		t.Fatal(err)
	}
	if !inner.aliased {
		t.Fatal("the alias query never ran")
	}
	if slices.ContainsFunc(results, func(r core.Release) bool { return r.Private }) {
		t.Fatalf("the private alias copy reached the completed results: %v", results)
	}
	calls := hinter.calls()
	if len(calls) != 1 || !slices.Equal(calls[0], []string{hintHashShared, hintHashPublic}) {
		t.Fatalf("asked %v, want one ask with both public hashes", calls)
	}
}

// A completed candidate set reused from the search cache goes through the
// same finaliser again, as hints last 30 minutes and cached results for
// hours; within the plugin side's 30-minute reservation the reuse is
// turned away before anything is asked.
func TestSearchCacheHintsAskOnReuse(t *testing.T) {
	inner := &aliasIndexer{canonical: []core.Release{
		hintTorrent("public", "Show.S01E28.1080p.WEB-DL-GRP", hintHashPublic, false),
		hintTorrent("shared", "Show.S01E28.720p.WEB-DL-GRP", hintHashShared, false),
	}}
	svc, hinter := newHintSearchService(t, inner)
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 10*time.Second)
	defer cancel()
	search := func(fresh bool) bool {
		req := svc.searchRequest(ctx, hintSearchTitle())
		_, cached, err := svc.searchWithNumbering(ctx, &req, fresh)
		if err != nil {
			t.Fatal(err)
		}
		return cached
	}
	if search(true) || len(hinter.calls()) != 1 {
		t.Fatalf("the first search asked %d times, want once", len(hinter.calls()))
	}
	if !search(false) {
		t.Fatal("the second search was not answered from cache")
	}
	calls := hinter.calls()
	if len(calls) != 2 || !slices.Equal(calls[1], calls[0]) {
		t.Fatalf("reuse asked %v, want the same hashes again", calls)
	}
	hinter.mu.Lock()
	hinter.reserve = true
	hinter.mu.Unlock()
	if !search(false) {
		t.Fatal("the third search was not answered from cache")
	}
	if n := len(hinter.calls()); n != 2 {
		t.Fatalf("a reuse within the reservation asked (%d asks)", n)
	}
}

// rescueAliasIndexer answers the rescue search like the plain one.
type rescueAliasIndexer struct{ *aliasIndexer }

func (r rescueAliasIndexer) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return r.Search(ctx, req)
}

// A rescue answer reused from the search cache goes through the same
// finaliser as a live one before it is ranked, so hints that ran out are
// asked for again; within the plugin side's 30-minute reservation nothing
// is asked.
func TestSearchCacheHintsAskOnRescueReuse(t *testing.T) {
	inner := rescueAliasIndexer{&aliasIndexer{canonical: []core.Release{
		hintTorrent("public", "Show.S01E28.1080p.WEB-DL-GRP", hintHashPublic, false),
		hintTorrent("shared", "Show.S01E28.720p.WEB-DL-GRP", hintHashShared, false),
	}}}
	svc, hinter := newHintSearchService(t, inner)
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeRescue), 10*time.Second)
	defer cancel()
	req := svc.searchRequest(ctx, hintSearchTitle())
	if _, path := svc.searchRescue(ctx, req); path != "live-complete" || len(hinter.calls()) != 1 {
		t.Fatalf("the live rescue answered from %q and asked %d times, want once", path, len(hinter.calls()))
	}
	results, path := svc.searchRescue(ctx, req)
	if path != "cache" || len(results) != 2 {
		t.Fatalf("the second rescue answered %d results from %q, want both from the cache", len(results), path)
	}
	calls := hinter.calls()
	if len(calls) != 2 || !slices.Equal(calls[1], calls[0]) {
		t.Fatalf("the cached rescue asked %v, want the same hashes again", calls)
	}
	hinter.mu.Lock()
	hinter.reserve = true
	hinter.mu.Unlock()
	if _, path := svc.searchRescue(ctx, req); path != "cache" || len(hinter.calls()) != 2 {
		t.Fatalf("a cached rescue within the reservation asked (%d asks, from %q)", len(hinter.calls()), path)
	}
}

// blockedHinter is a searchHinter whose plugin stays blocked until release
// is closed (or its deadline ends).
type blockedHinter struct {
	searchHinter
	entered, exited, release chan struct{}
}

func (h *blockedHinter) SearchCacheHints(ctx context.Context, key string, cands []debrid.CacheHintCandidate, found func(map[string][]string)) {
	defer func() { h.exited <- struct{}{} }()
	h.searchHinter.SearchCacheHints(ctx, key, cands, found)
	h.entered <- struct{}{}
	select {
	case <-h.release:
	case <-ctx.Done():
	}
}

// A fresh search, a search reused from the cache and a Play all return
// while the search-time plugin is still blocked: the ask runs in the
// background and nobody waits for it.
func TestSearchCacheHintsNeverWait(t *testing.T) {
	inner := &aliasIndexer{canonical: episodeTorrents()}
	hinter := &blockedHinter{entered: make(chan struct{}, 4), exited: make(chan struct{}, 4), release: make(chan struct{})}
	svc := newHintSearchServiceWith(t, inner, hinter)
	ctx := hintPlaybackCtx(t)
	blocked := func(step string) {
		t.Helper()
		select {
		case <-hinter.exited:
			t.Fatalf("%s waited for the plugin", step)
		default:
		}
	}
	for _, fresh := range []bool{true, false} {
		req := svc.searchRequest(ctx, hintSearchTitle())
		if _, cached, err := svc.searchWithNumbering(ctx, &req, fresh); err != nil || cached == fresh {
			t.Fatalf("fresh %v: cached %v, %v", fresh, cached, err)
		}
		if fresh {
			<-hinter.entered
		}
		blocked(map[bool]string{true: "the fresh search", false: "the reused search"}[fresh])
	}
	_, _ = svc.Resolve(ctx, core.ResolveRequest{Title: hintSearchTitle(), Client: webCaps()})
	blocked("Play")
	close(hinter.release)
	<-hinter.exited
}

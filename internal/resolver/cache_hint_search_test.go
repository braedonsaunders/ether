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

// searchHinter records the search-time asks; Play's ask is off.
type searchHinter struct {
	mu    sync.Mutex
	keys  []string
	asked [][]string
}

func (h *searchHinter) Enabled() bool { return false }
func (h *searchHinter) CacheHints(context.Context, []debrid.CacheHintCandidate, func(map[string][]string)) {
}
func (h *searchHinter) SearchReady(string) bool { return true }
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
	cfg := testCfg()
	cfg.Debrid = config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}
	rd := &realDebridLike{inAcct: map[string]string{}}
	dsvc := debrid.NewService(cfg.Debrid, debrid.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) { return rd, nil }})
	hinter := &searchHinter{}
	dsvc.SetCacheHinter(hinter)
	svc := New(debrid.NewIndexer(inner, dsvc), nil, nil, cfg, Options{EpisodeNumbering: func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error) {
		return core.ReleaseNumbering{Aliases: []core.EpisodeNumber{{Season: 2, Episode: 1}}}, nil
	}})
	t.Cleanup(func() { _ = svc.Close() })
	return svc, hinter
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

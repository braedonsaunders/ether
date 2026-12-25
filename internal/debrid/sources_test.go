package debrid

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
)

// inventoryInner is an inner indexer that reports its configured sources.
type inventoryInner struct {
	fakeInner
	missing error
	torrent bool
}

func (i *inventoryInner) MissingSources() error   { return i.missing }
func (i *inventoryInner) HasTorrentIndexer() bool { return i.torrent }

func TestIndexerMissingSources(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	usenet := false
	inner := &inventoryInner{}
	x := NewIndexer(inner, h.svc)
	// Without the Usenet check wired, only "no indexers at all" is known.
	if err := x.MissingSources(); err != nil {
		t.Fatalf("unwired: %v", err)
	}
	x.SetUsenetReady(func() bool { return usenet })
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoTorrentSources) || !errors.Is(err, core.ErrNoSources) || !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("debrid only, no torrent indexer: %v", err)
	}
	inner.torrent = true
	if err := x.MissingSources(); err != nil {
		t.Fatalf("torrent indexer present: %v", err)
	}
	inner.torrent, usenet = false, true
	if err := x.MissingSources(); err != nil {
		t.Fatalf("usenet provider present: %v", err)
	}
	inner.missing = core.ErrNoSources
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNoTorrentSources) {
		t.Fatalf("no indexers: %v", err)
	}
	// An enabled plugin source is a source, though not a Usenet provider.
	inner.missing, usenet = nil, false
	plugins := true
	x.SetPluginSources(func() bool { return plugins })
	if err := x.MissingSources(); err != nil {
		t.Fatalf("plugin source present: %v", err)
	}
	if x.UsenetReady() {
		t.Fatal("a plugin source counted as a Usenet provider")
	}
	plugins = false
	if err := x.MissingSources(); !errors.Is(err, core.ErrNoTorrentSources) {
		t.Fatalf("plugin source off again: %v", err)
	}
	// Without debrid, a missing torrent indexer is not a problem.
	h.svc.UpdateConfig(config.Debrid{})
	if err := x.MissingSources(); err != nil {
		t.Fatalf("debrid off: %v", err)
	}
}

// With every Usenet provider off, an enabled plugin source must not keep
// Usenet releases in search: each would fail in Play before the plugin's own
// links were tried. Its links stay, and Usenet returns with a provider.
func TestPluginSourceDoesNotKeepUsenetReleasesWithoutProvider(t *testing.T) {
	r := newDirectRig(t, config.Debrid{})
	link := r.release("plugin")
	nzb := core.Release{ID: "nzb", Name: "Movie.2014.1080p", NZBURL: "https://ix.example/x.nzb", Protocol: core.ProtocolUsenet}
	inner := &fakeInner{results: []core.Release{nzb, link}}
	x := NewIndexer(inner, r.svc)
	usenet := false
	x.SetUsenetReady(func() bool { return usenet })
	x.SetPluginSources(func() bool { return true })
	ids := func() map[string]string {
		t.Helper()
		rels, err := x.Search(context.Background(), core.SearchRequest{Type: core.TypeMovie, Title: "Movie"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, rel := range rels {
			out[rel.ID] = rel.Protocol
		}
		return out
	}
	if got := ids(); len(got) != 1 || got["http-plugin"] != core.ProtocolHTTP {
		t.Fatalf("no Usenet provider, plugin source on: %v, want only the plugin link", got)
	}
	before := inner.fetched.Load()
	if _, err := x.FetchNZB(context.Background(), nzb); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("Usenet release without a provider: %v", err)
	}
	if inner.fetched.Load() != before {
		t.Fatal("fetched an NZB with no Usenet provider to read it")
	}
	usenet = true
	if got := ids(); got["nzb"] != core.ProtocolUsenet || got["http-plugin"] != core.ProtocolHTTP {
		t.Fatalf("Usenet provider on: %v", got)
	}
}

// A provider paused after rejecting its key keeps reporting ErrAuth, so a
// later play can say the key was rejected rather than "not available".
func TestAuthPauseStaysClassifiable(t *testing.T) {
	h := newHarness(t, 1<<20, "realdebrid")
	h.cacheEverywhere(testHash)
	p := h.provs["realdebrid-0"]
	p.mu.Lock()
	p.authFail = true
	p.mu.Unlock()
	for i := range 2 {
		_, err := h.svc.Acquire(context.Background(), torrentRelease("t"))
		if !errors.Is(err, ErrAuth) || !errors.Is(err, core.ErrDebridAuth) {
			t.Fatalf("acquire %d: %v", i, err)
		}
		if i == 1 && !strings.Contains(err.Error(), "paused") {
			t.Fatalf("second acquire should hit the auth pause: %v", err)
		}
	}
}

// listingAddon is an add-on that lists these rows whatever it is asked, once it may.
type listingAddon struct {
	rows []core.Release
	wait <-chan struct{}
}

func (a listingAddon) Search(ctx context.Context, _ core.SearchRequest, _ func(context.Context, string) error) ([]core.Release, error) {
	if a.wait != nil {
		select {
		case <-a.wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return slices.Clone(a.rows), nil
}

func (listingAddon) FetchNZB(context.Context, core.Release, func(context.Context, string) error) ([]byte, error) {
	return nil, core.ErrNotFound
}

func (listingAddon) ResolveTorrent(_ context.Context, r core.Release, _ func(context.Context, string) error) (core.Release, error) {
	return r, nil
}

// What a search may not use is gone before doubles are folded and before an account is
// asked about it, however the search is made. The same search again asks no account
// anew. Add-on a lists an NZB and a torrent, and b
// lists the same torrent.
func TestSourcesLeaveOutRowsOfAddons(t *testing.T) {
	const name = "Movie.2024.1080p.WEB-DL-GRP"
	listed := func(id, indexer, protocol string) core.Release {
		r := core.Release{ID: id, GUID: id, Name: name, Indexer: indexer, IndexerID: indexer, Protocol: protocol, Size: 4 << 30}
		if protocol == core.ProtocolTorrent {
			r.InfoHash = testHash
		}
		return r
	}
	lists := map[string][]core.Release{
		"a": {listed("nzb-a", "plugin:a", core.ProtocolUsenet), listed("torrent-a", "plugin:a", core.ProtocolTorrent)},
		"b": {listed("torrent-b", "plugin:b", core.ProtocolTorrent)},
	}
	only := func(from string, ids ...string) *core.SourcePolicy {
		return core.NewSourcePolicy(nil, "", &core.ReleaseSources{From: from, Indexers: ids})
	}
	// late lets the answer of b come.
	ways := map[string]func(x *Indexer, req core.SearchRequest, late func()) ([]core.Release, error){
		"search": func(x *Indexer, req core.SearchRequest, late func()) ([]core.Release, error) {
			late()
			return x.Search(t.Context(), req)
		},
		"arrivals": func(x *Indexer, req core.SearchRequest, late func()) ([]core.Release, error) {
			late()
			var mu sync.Mutex
			var got []core.Release
			_, err := x.SearchWith(t.Context(), req, func(batch []core.Release) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, batch...)
			})
			return got, err
		},
		"with options": func(x *Indexer, req core.SearchRequest, late func()) ([]core.Release, error) {
			late()
			res, err := x.SearchWithOptions(t.Context(), req, core.IndexerSearchOptions{})
			return res.Releases, err
		},
		"continued": func(x *Indexer, req core.SearchRequest, late func()) ([]core.Release, error) {
			var later func(context.Context) core.IndexerSearchResult
			res, err := x.SearchWithOptions(t.Context(), req, core.IndexerSearchOptions{FirstResults: true, SettleSet: true,
				ContinueSearch: func(snapshot func(context.Context) core.IndexerSearchResult) { later = snapshot }})
			if err != nil || later == nil {
				return nil, fmt.Errorf("nothing is left to come: %v", err)
			}
			late()
			for len(res.Pending) > 0 && t.Context().Err() == nil {
				time.Sleep(time.Millisecond)
				res = later(t.Context())
			}
			return res.Releases, nil
		},
	}
	for _, tc := range []struct {
		name    string
		sources *core.SourcePolicy
		want    string
		asks    bool
	}{
		{"nothing chosen", nil, "nzb-a torrent-a torrent-b", true},
		{"debrid only", only(core.SourcesDebrid), "torrent-a torrent-b", true},
		{"Usenet only, with both named", only(core.SourcesUsenet, "plugin:a", "plugin:b"), "nzb-a", false},
		{"one takes Usenet from a, one debrid from b", core.OneOfSourcePolicies(only(core.SourcesUsenet, "plugin:a"), only(core.SourcesDebrid, "plugin:b")), "nzb-a torrent-b", true},
	} {
		for how, search := range ways {
			t.Run(tc.name+"/"+how, func(t *testing.T) {
				h := newHarness(t, 1<<20, "torbox")
				account := h.provs["torbox-0"]
				account.bulk = true
				account.cached[testHash] = true
				wait := make(chan struct{})
				m := newznab.NewManager(nil, []config.Indexer{
					{ID: "plugin:a", Name: "A", Kind: config.IndexerKindAddon, Plugin: "a", Protocol: "torrent", Enabled: true},
					{ID: "plugin:b", Name: "B", Kind: config.IndexerKindAddon, Plugin: "b", Protocol: "torrent", Enabled: true, Priority: 1},
				}, newznab.Options{Backend: func(c config.Indexer) (newznab.Backend, error) {
					if c.Plugin == "b" {
						return listingAddon{lists["b"], wait}, nil
					}
					return listingAddon{rows: lists["a"]}, nil
				}})
				defer m.Close()
				x, late := NewIndexer(m, h.svc), sync.OnceFunc(func() { close(wait) })
				req := core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2024, Sources: tc.sources}
				got, err := search(x, req, late)
				if err != nil {
					t.Fatal(err)
				}
				ids := map[string]bool{}
				for _, r := range got {
					for _, r := range append(r.Fallbacks, r) {
						for id, rows := range lists {
							for _, l := range rows {
								if r.IndexerID == "plugin:"+id && r.Protocol == l.Protocol {
									ids[l.ID] = true
								}
							}
						}
					}
				}
				if found := strings.Join(slices.Sorted(maps.Keys(ids)), " "); found != tc.want {
					t.Errorf("found %q, want %q", found, tc.want)
				}
				// A search that goes on asks nobody as long as it does.
				if asked := account.callCount("check") > 0; asked != (tc.asks && how != "continued") {
					t.Errorf("the account is asked: %v", asked)
				}
				checks := account.callCount("check")
				if how != "continued" {
					if _, err := search(x, req, late); err != nil || account.callCount("check") != checks {
						t.Errorf("again the account is asked %d times, %v", account.callCount("check")-checks, err)
					}
				}
			})
		}
	}
}

// warmedAccount counts how often its list is read in the background.
type warmedAccount struct {
	*fakeProvider
	read atomic.Int64
}

func (a *warmedAccount) findBackground(context.Context, string) string {
	a.read.Add(1)
	return ""
}

// An account's list is read ahead of a search only if a torrent can come of it.
func TestAccountListIsReadForTorrentsOnly(t *testing.T) {
	account := &warmedAccount{fakeProvider: newFakeProvider("torbox", nil, nil)}
	accounts := NewService(config.Debrid{Providers: []config.DebridProvider{{ID: "a", Kind: "torbox", APIKey: "k", Enabled: true}}},
		Options{NewProvider: func(config.DebridProvider, ProviderOptions) (Provider, error) { return account, nil }})
	defer accounts.Close()
	m := newznab.NewManager(nil, []config.Indexer{
		{ID: "nzb", Name: "News", URL: "https://nzb.invalid", Enabled: true},
		{ID: "tor", Name: "Tracker", URL: "https://tor.invalid", Protocol: "torrent", Enabled: true},
	}, newznab.Options{})
	defer m.Close()
	x := NewIndexer(m, accounts)
	only := func(from string, ids ...string) *core.SourcePolicy {
		return core.NewSourcePolicy(nil, "", &core.ReleaseSources{From: from, Indexers: ids})
	}
	for _, tc := range []struct {
		name string
		req  core.SearchRequest
		want bool
	}{
		{"nothing chosen", core.SearchRequest{}, true},
		{"debrid only", core.SearchRequest{Sources: only(core.SourcesDebrid)}, true},
		{"Usenet only", core.SearchRequest{Sources: only(core.SourcesUsenet)}, false},
		{"an indexer without torrents", core.SearchRequest{Sources: only("", "nzb")}, false},
		{"a plugin's own library", core.SearchRequest{Sources: only("", "nzb"), SourceLibrary: "music"}, true},
		{"a plugin's own library, Usenet only", core.SearchRequest{Sources: only(core.SourcesUsenet), SourceLibrary: "music"}, false},
	} {
		account.read.Store(0)
		x.warmAccountLists(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeDetail), tc.req)
		if got := account.read.Load() > 0; got != tc.want {
			t.Errorf("%s: the list is read: %v", tc.name, got)
		}
	}
}

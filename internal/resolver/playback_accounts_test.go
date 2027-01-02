package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestStoredPlaybackAccounts(t *testing.T) {
	ctx, private := core.WithPrivateHashes(t.Context())
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 1}}
	req.Client.Protocol = "plex"
	name := fmt.Sprintf("%s.%d.", req.Title.Title, req.Title.Year)
	hash := strings.Repeat("a7", 20)
	bt := vault.Entry{Key: vault.TorrentKey(hash), Kind: vault.KindTorrent, Name: name + "1080p.WEB-DL.H264", Size: 6000 << 20, Private: true}
	nzb := vault.Entry{Key: "news", Kind: vault.KindUsenet, Name: name + "720p.WEB-DL.H264", Size: 3000 << 20, Health: vault.HealthOK}
	v := &replayVault{entries: []vault.Entry{bt, nzb}}
	accounts := debrid.NewService(config.Debrid{}, debrid.Options{
		Logger: slog.New(slog.DiscardHandler),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) {
			return &realDebridLike{inAcct: map[string]string{}}, nil
		},
	})
	defer accounts.Close()
	live := rel("live", name+"720p.WEB-DL.H264", 2800)
	live.Protocol = core.ProtocolUsenet
	inner := &fakeIndexer{}
	idx := debrid.NewIndexer(inner, accounts)
	usenet := true
	idx.SetUsenetReady(func() bool { return usenet })
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{Vault: v, Verifier: v})
	defer s.Close()
	nzb.HealthAt = s.now()
	v.entries[1] = nzb
	search := s.cachedSearchRequest(req.Title)
	profile := core.QualityProfile{MaxHeight: 1080, Language: "any"}
	play := func(want string) {
		t.Helper()
		res, err := s.resolve(ctx, req, profile, config.Quality{}, profileDecision{})
		if want == "" {
			if res != nil || !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, debrid.ErrNoProvider) {
				t.Errorf("empty selection: %v, %v", res, err)
			}
			return
		}
		if err != nil || res == nil || res.Release.ID != want {
			t.Errorf("want %s, got %v, %v", want, res, err)
		}
	}
	rows, _ := s.libraryReleases(ctx, req, search)
	if len(rows) != 1 || rows[0].Protocol != core.ProtocolUsenet || !slices.Contains(private.Hashes(), hash) {
		t.Errorf("expected just the NZB and a private hash note, got %v, %v", idsForKeep(rows), private.Hashes())
	}
	pin := vaultSearchRelease(bt)
	if err := s.saveViewerChoice(ctx, ViewerChoice{Key: req.Title.Key, UserID: req.User.ID, Scope: "title", Release: pin}); err != nil {
		t.Fatal(err)
	}
	if i, _ := s.MatchViewerChoice(ctx, req.User.ID, req.Title, []core.Release{pin}); i >= 0 || s.ActiveViewerChoiceRelease(ctx, req) != "" {
		t.Error("saved version selected without an account")
	}
	s.con.mu.Lock()
	s.con.setPinLocked(Pin{TitleKey: req.Title.Key, Release: pin})
	s.con.mu.Unlock()
	if s.PinnedReleaseID(req) != "" || !s.VersionSourceUnavailable(req.Title.Key, pin) || s.RememberedReleaseAllowed(ctx, req.Title, pin) {
		t.Error("an old pin or remembered copy bypassed the account check")
	}
	observed := map[core.RatingKey]core.ReleaseVariant{req.Title.Key: {Release: pin, DiscFormat: "bluray"}}
	if len(s.CachedDiscVariants(ctx, observed)[req.Title.Key]) != 0 {
		t.Error("calendar still offers a disc without its account")
	}
	privateCtx, notes := core.WithPrivateHashes(t.Context())
	pass := resolvePass{s: s, req: req, title: req.Title, ctx: privateCtx}
	pass.choosePin()
	if !slices.Contains(notes.Hashes(), hash) {
		t.Error("lost private note for a skipped pin")
	}
	pass.ctx = context.WithValue(ctx, preparedAutoKey{}, &core.Resolution{Release: pin, Alternates: []core.Release{pin, live}})
	pass.loadPrepared()
	if pass.prepared != nil || len(pass.preparedAlternates) != 1 || pass.preparedAlternates[0].ID != live.ID {
		t.Error("prepared source did not yield to its playable alternate")
	}
	play("vault-news")
	v.entries = []vault.Entry{bt}
	inner.releases = []core.Release{live}
	both := s.normalizeSearchResults(search, []core.Release{pin, vaultSearchRelease(nzb)})
	s.storeSearchCache(search, both)
	s.unionReleaseSet(req.Title.Key, both)
	menu := func(want string) {
		t.Helper()
		versions, err := s.Variants(ctx, req, 8)
		if err != nil || len(versions) == 0 {
			t.Errorf("no menu for %s: %v", want, err)
		}
		for _, version := range versions {
			if version.Release.Protocol != want {
				t.Errorf("menu lists %s, want only %s", version.Release.Protocol, want)
			}
		}
		for _, app := range []core.Protocol{"plex", "jellyfin", "emby", "vela"} {
			request := req
			request.Client.Protocol = app
			request.PlayedRelease, request.PlayedReleaseRecord, request.ResumePlayback = pin.ID, &pin, true
			slots, err := s.VersionSlots(ctx, request, 8, true)
			if err != nil {
				t.Error(err)
			}
			choices, err := s.ReleaseChoices(core.WithMenuChoices(ctx), request, false)
			if err != nil {
				t.Error(err)
			}
			found := false
			for _, slot := range append(slots, choices...) {
				r := slot.Release
				if r.ID == "" || strings.HasPrefix(r.ID, core.VersionSelectorPrefix) {
					continue
				}
				found = true
				if r.Protocol != want {
					t.Errorf("%s lists %s, want only %s", app, r.ID, want)
				}
			}
			if !found {
				t.Errorf("%s has no copy for protocol %q", app, want)
			}
		}
	}
	menu(core.ProtocolUsenet)
	s.SourcesChanged(ctx)
	play("live")
	accounts.UpdateConfig(config.Debrid{Providers: []config.DebridProvider{{ID: "account", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}})
	if s.PinnedReleaseID(req) != pin.ID || s.ActiveViewerChoiceRelease(ctx, req) != pin.ID {
		t.Error("restored account did not restore the pin")
	}
	usenet = false
	v.entries = []vault.Entry{bt, nzb}
	rows, _ = s.libraryReleases(ctx, req, search)
	if len(rows) != 1 || rows[0].Protocol != core.ProtocolTorrent {
		t.Errorf("account restored: %v", idsForKeep(rows))
	}
	s.storeSearchCache(search, both)
	if len(s.CachedDiscVariants(ctx, observed)[req.Title.Key]) == 0 {
		t.Error("calendar lost the disc after the account returned")
	}
	menu(core.ProtocolTorrent)
	accounts.UpdateConfig(config.Debrid{})
	s.SourcesChanged(ctx)
	play("")
}

type accountLostIndexer struct {
	*fakeIndexer
	lost error
}

func (f accountLostIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if r.ID == "top" {
		if f.lost == nil {
			idx := debrid.NewIndexer(f.fakeIndexer, nil)
			idx.SetUsenetReady(func() bool { return false })
			return idx.FetchNZB(ctx, r)
		}
		return nil, fmt.Errorf("opening: %w", f.lost)
	}
	return f.fakeIndexer.FetchNZB(ctx, r)
}

func TestAccountLostAfterSearch(t *testing.T) {
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	name := fmt.Sprintf("%s.%d.", req.Title.Title, req.Title.Year)
	top := torrent(rel("top", name+"1080p.WEB-DL.H264", 6000))
	lower := rel("lower", name+"480p.WEB-DL.H264", 1500)
	lower.Protocol = core.ProtocolUsenet
	for _, tc := range []struct {
		name       string
		lost       error
		pin, alone bool
	}{
		{name: "removed", lost: debrid.ErrNoProvider},
		{name: "removed while pinned", lost: debrid.ErrNoProvider, pin: true},
		{name: "refused", lost: debrid.ErrAuth},
		{name: "refused while pinned", lost: debrid.ErrAuth, pin: true},
		{name: "Usenet removed"},
		{name: "no other copy", lost: debrid.ErrNoProvider, alone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []core.Release{top, lower}
			if tc.lost == nil {
				rows[0].Protocol, rows[0].InfoHash = core.ProtocolUsenet, ""
				rows[1] = torrent(rows[1])
			}
			if tc.alone {
				rows = rows[:1]
			}
			idx := accountLostIndexer{&fakeIndexer{releases: rows}, tc.lost}
			s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()
			if tc.pin {
				s.con.mu.Lock()
				s.con.setPinLocked(Pin{TitleKey: req.Title.Key, Release: top})
				s.con.mu.Unlock()
			}
			res, err := s.resolve(t.Context(), req, core.QualityProfile{MaxHeight: 1080, Language: "any"}, config.Quality{}, profileDecision{})
			if tc.alone {
				if !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, debrid.ErrNoProvider) {
					t.Errorf("no other release: %v", err)
				}
			} else if err != nil || res == nil || res.Release.ID != lower.ID {
				t.Errorf("lower copy skipped: %v", err)
			}
		})
	}
}

func TestCachedAddonKeepsDirectLink(t *testing.T) {
	idx := debrid.NewIndexer(&fakeIndexer{}, nil)
	idx.SetUsenetReady(func() bool { return false })
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	for _, protocol := range []string{core.ProtocolTorrent, core.ProtocolUsenet} {
		stored := []core.Release{{ID: "addon", Protocol: protocol, StreamURL: "https://example.invalid/video"}}
		rows := s.routedReleases(t.Context(), stored)
		if len(rows) != 1 || rows[0].Protocol != core.ProtocolHTTP || rows[0].StreamURL != stored[0].StreamURL || stored[0].Protocol != protocol {
			t.Errorf("direct link lost or stored release changed for %q", protocol)
		}
	}
}

func TestConsoleRankAfterAccountLoss(t *testing.T) {
	ctx := t.Context()
	accounts := debrid.NewService(config.Debrid{}, debrid.Options{Logger: slog.New(slog.DiscardHandler)})
	defer accounts.Close()
	s := New(debrid.NewIndexer(&fakeIndexer{}, accounts), fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	ep := episodeTitle()
	prefix := fmt.Sprintf("%s.S%02dE%02d.", ep.ShowTitle, ep.Season, ep.Episode)
	rows := []core.Release{
		torrent(rel("removed", prefix+"1080p.WEB-DL.H264", 2500)),
		rel("available", prefix+"720p.WEB-DL.H264", 1200),
	}
	search := s.cachedSearchRequest(ep)
	s.storeSearchCache(search, s.normalizeSearchResults(search, rows))
	check := func(view, winner string, releases []ConsoleRelease) {
		t.Helper()
		if winner != "available" || len(releases) != 1 || releases[0].Release.ID != winner || !releases[0].Winner || releases[0].Rank != 1 {
			t.Errorf("%s winner %q, listed %v", view, winner, releases)
		}
	}
	single, err := s.SearchReleases(ctx, ep, SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("episode", single.Winner, single.Releases)
	season, err := s.SeasonReleases(ctx, nil, []core.Title{*ep}, SearchOptions{})
	if err != nil || len(season.Episodes) != 1 {
		t.Fatalf("season search: %v", err)
	}
	check("season", season.Episodes[0].Winner, season.Episodes[0].Releases)
}

func TestOptimisticSlotLosesAccount(t *testing.T) {
	cfg := testCfg()
	cfg.Resolver.OptimisticStart = true
	cfg.Resolver.OneVersionPerResolution = true
	title := matrixTitle()
	name := fmt.Sprintf("%s.%d.1080p.WEB-DL.H264", title.Title, title.Year)
	slot := versionSlot{Kind: "resolution", Height: 1080}.id()
	for _, tc := range []struct {
		name          string
		prefer        string
		top           core.Release
		lost          error
		preferredOnly bool
	}{
		{"torrent", slot, torrent(rel("top", name, 6000)), debrid.ErrNoProvider, false},
		{"Usenet", slot, usenetRel("top", name, 6000), debrid.ErrNoUsenetProvider, true},
		{"exact Usenet copy", "top", usenetRel("top", name, 6000), debrid.ErrNoUsenetProvider, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := accountLostIndexer{&fakeIndexer{releases: []core.Release{tc.top}}, tc.lost}
			s := New(idx, fakeHealth{}, nil, cfg, Options{})
			defer s.Close()
			req := core.ResolveRequest{Title: title, Client: webCaps(), PreferredOnly: tc.preferredOnly, Prefer: tc.prefer}
			res, err := s.Resolve(core.WithExplicitPlay(t.Context()), req)
			if res != nil || !errors.Is(err, core.ErrNotAvailable) || errors.Is(err, tc.lost) {
				t.Fatalf("want no source after losing the only account, got %v", err)
			}
		})
	}
}

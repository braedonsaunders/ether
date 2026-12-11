package resolver

import (
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// st is the cache state of a release: bytes cached of size, last played.
type st struct {
	bytes, size int64
	played      time.Time
}

var (
	full     = st{bytes: 1000, size: 1000, played: time.Unix(1000, 0)}
	longAgo  = time.Unix(5000, 0)
	recently = time.Unix(9000, 0)
)

func rankWithTiers(t *testing.T, state map[string]st, mutate func(*Service, *core.QualityProfile), releases ...core.Release) []candidate {
	t.Helper()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	s.SetLocalCacheState(func(id string) (int64, int64, time.Time) { v := state[id]; return v.bytes, v.size, v.played })
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	profile := s.ProfileFor(webCaps(), nil)
	if mutate != nil {
		mutate(s, &profile)
	}
	parsed := make([]core.Release, len(releases))
	for i, r := range releases {
		parsed[i] = withParsed(r)
	}
	cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, parsed, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	return cands
}

func ids(cands []candidate) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = c.rel.ID
	}
	return out
}

// The incident: a complete copy with the lower score beats a barely cached one.
func TestCachedTierBeatsHigherScore(t *testing.T) {
	a := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 20000)
	b := rel("web", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000)
	base := rankWithTiers(t, nil, nil, a, b)
	if len(base) != 2 {
		t.Fatalf("cands=%v", ids(base))
	}
	lead, other := base[0].rel.ID, base[1].rel.ID
	got := rankWithTiers(t, map[string]st{other: full, lead: {bytes: 200, size: 1000}}, nil, a, b)
	if got[0].rel.ID != other || got[0].cacheTier != 2 || got[1].cacheTier != 0 {
		t.Fatalf("complete copy not first: %v tiers %d %d", ids(got), got[0].cacheTier, got[1].cacheTier)
	}
}

// The copy last played wins at tier 1 over an unplayed copy with more of it
// cached and a higher score; only one copy is tier 1; tier 2 beats tier 1.
func TestCachedTierLastPlayed(t *testing.T) {
	a := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 20000)
	b := rel("web", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000)
	c := rel("web2", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-OTHER", 4100)
	base := rankWithTiers(t, nil, nil, a, b)
	lead, other := base[0].rel.ID, base[1].rel.ID
	got := rankWithTiers(t, map[string]st{other: {bytes: 300, size: 1000, played: recently}, lead: {bytes: 600, size: 1000}}, nil, a, b)
	if got[0].rel.ID != other || got[0].cacheTier != 1 {
		t.Fatalf("last played 30%% copy not first: %v", ids(got))
	}
	// Two partial copies: only the newest played one is tier 1.
	got = rankWithTiers(t, map[string]st{other: {bytes: 300, size: 1000, played: recently}, lead: {bytes: 600, size: 1000, played: longAgo}}, nil, a, b, c)
	n := 0
	for _, x := range got {
		if x.cacheTier == 1 {
			n++
			if x.rel.ID != other {
				t.Fatalf("tier 1 on %s, want %s", x.rel.ID, other)
			}
		}
	}
	if n != 1 || got[0].rel.ID != other {
		t.Fatalf("tier-1 count %d, order %v", n, ids(got))
	}
	// Tier 2 beats tier 1.
	got = rankWithTiers(t, map[string]st{lead: full, other: {bytes: 300, size: 1000, played: recently}}, nil, a, b)
	if got[0].rel.ID != lead || got[0].cacheTier != 2 || got[1].cacheTier != 1 {
		t.Fatalf("tier 2 not ahead of tier 1: %v", ids(got))
	}
	// Never played, or size unknown and unplayed: no tier.
	got = rankWithTiers(t, map[string]st{other: {bytes: 300, size: 1000}, lead: {bytes: 5}}, nil, a, b)
	if got[0].cacheTier != 0 || got[1].cacheTier != 0 {
		t.Fatalf("unplayed copy got a tier: %d %d", got[0].cacheTier, got[1].cacheTier)
	}
}

// A cached copy does not cross the profile gates: wrong language, below the
// profile floor.
func TestCachedTierRespectsGates(t *testing.T) {
	good := rel("good", "The.Signal.1999.1080p.WEB-DL.FRENCH.AAC2.0.H264-GRP", 4000)
	wrongLang := rel("wrong", "The.Signal.1999.1080p.WEB-DL.ENGLISH.AAC2.0.H264-GRP", 4000)
	low := rel("low", "The.Signal.1999.480p.WEB-DL.FRENCH.AAC2.0.H264-GRP", 900)
	mut := func(_ *Service, p *core.QualityProfile) {
		p.MinHeight = 720
		p.Language = "fr"
		p.AudioLanguageMode = core.AudioLanguageModeRequired
	}
	got := rankWithTiers(t, map[string]st{"wrong": full, "low": full}, mut, good, wrongLang, low)
	if len(got) == 0 || got[0].rel.ID != "good" {
		t.Fatalf("cached wrong-language or below-floor copy won: %v", ids(got))
	}
}

// An owner's local file still beats a cached release.
func TestCachedTierBelowLocalFile(t *testing.T) {
	local := rel("local", "The.Signal.1999.1080p.WEB-DL.FRENCH.AAC2.0.H264-GRP.mkv", 900)
	local.Protocol = "direct"
	local.GUID = "plugin:tv.ether.examples.local-folders:file:/media/The.Signal.1999.mkv"
	local.IndexerID = "plugin:tv.ether.examples.local-folders"
	remote := rel("remote", "The.Signal.1999.1080p.WEB-DL.FRENCH.AAC2.0.H264-GRP", 6000)
	cfg := testCfg()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	defer s.Close()
	s.SetLocalCacheState(func(id string) (int64, int64, time.Time) {
		if id == "remote" {
			return full.bytes, full.size, full.played
		}
		return 0, 0, time.Time{}
	})
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	profile := s.ProfileFor(webCaps(), nil)
	profile.MinHeight = 720
	profile.Language = "fr"
	profile.AudioLanguageMode = core.AudioLanguageModeRequired
	cands, _, err := s.rankCandidates(t.Context(), req, searchRequestFor(req.Title), profile, []core.Release{withParsed(remote), withParsed(local)}, nil, "")
	if err != nil || len(cands) != 2 || cands[0].rel.ID != "local" {
		t.Fatalf("local file not first: %v err=%v", ids(cands), err)
	}
}

// A verified uncached lead does not move a cached equivalent behind it.
func TestCachedTierSurvivesRouteSourcesAndVerifiedLead(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	mk := func(id string, tier int, verified bool, score float64) candidate {
		r := withParsed(rel(id, "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000))
		r.Score = score
		return candidate{rel: r, cacheTier: tier, verified: verified, langOK: true, keys: keysFor(r, false, rankContext{})}
	}
	cands := []candidate{mk("uncachedVerified", 0, true, 100), mk("cached", 2, false, 90)}
	got := s.orderCandidates(cands, matrixTitle(), nil)
	if got[0].rel.ID != "cached" {
		t.Fatalf("verified uncached lead overtook the cached copy: %v", ids(got))
	}
	// prioritizeOwnerTracks keeps tier among equally accepted copies, but
	// never lifts a below-score copy over a strict one.
	soft := mk("softCached", 2, false, 50)
	soft.belowScore = true
	strict := mk("strictUncached", 0, false, 100)
	list := []candidate{strict, soft}
	prioritizeOwnerTracks(list)
	if list[0].rel.ID != "strictUncached" {
		t.Fatalf("cached below-score copy crossed the gate: %v", ids(list))
	}
	if !weakerPlaybackPreference(got[1], got[0]) {
		t.Fatal("history of an uncached copy must not undo a cached lead")
	}
}

func TestCacheTierPacksAndTorrentsStayZero(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	s.SetLocalCacheState(func(string) (int64, int64, time.Time) { return full.bytes, full.size, full.played })
	tor := rel("tor", "x", 1)
	tor.Protocol = core.ProtocolTorrent
	cands := []candidate{{rel: rel("ep", "x", 1)}, {rel: rel("pack", "x", 1), keys: rankKeys{pack: true}}, {rel: tor}}
	s.assignCacheTiers(cands)
	if cands[0].cacheTier != 2 || cands[1].cacheTier != 0 || cands[2].cacheTier != 0 {
		t.Fatalf("tiers episode/pack/torrent = %d %d %d", cands[0].cacheTier, cands[1].cacheTier, cands[2].cacheTier)
	}
}

// Upstream's audio-evidence gate (confirmed before named before unknown) is
// not crossed by a cached copy when the owner-track sort re-orders the list.
func TestCachedTierKeepsAudioEvidenceGate(t *testing.T) {
	mk := func(id string, tier int, ev core.AudioEvidence) candidate {
		return candidate{rel: rel(id, "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000), cacheTier: tier, audioEvidence: ev, langOK: true}
	}
	list := []candidate{mk("confirmedUncached", 0, core.AudioConfirmed), mk("unknownCached", 2, core.AudioUnknown)}
	prioritizeOwnerTracks(list)
	if list[0].rel.ID != "confirmedUncached" {
		t.Fatalf("cached copy crossed the audio-evidence gate: %v", ids(list))
	}
}

// A range pack shares one release ID across the episodes it names, so complete
// cached bytes of one of its files must not make it a cached copy of another.
func TestCacheTierRangePackStaysZero(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	s.SetLocalCacheState(func(string) (int64, int64, time.Time) { return full.bytes, full.size, full.played })
	rangePack := rel("range", "x", 1)
	rangePack.Info.Episodes = []int{59, 60, 61}
	single := rel("ep", "x", 1)
	single.Info.Episodes = []int{60}
	cands := []candidate{{rel: rangePack}, {rel: single}}
	s.assignCacheTiers(cands)
	if cands[0].cacheTier != 0 || cands[1].cacheTier != 2 {
		t.Fatalf("tiers range/single = %d %d, want 0 2", cands[0].cacheTier, cands[1].cacheTier)
	}
}

// The decision hands the chosen copy's tier to the session through the
// Resolution, so playback never recomputes it late.
func TestResolutionCarriesCacheTier(t *testing.T) {
	a := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 20000)
	b := rel("web", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000)
	base := rankWithTiers(t, nil, nil, a, b)
	other := base[1].rel.ID
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	for _, tc := range []struct {
		state st
		want  int
	}{{full, 2}, {st{bytes: 300, size: 1000, played: recently}, 1}, {st{}, 0}} {
		got := rankWithTiers(t, map[string]st{other: tc.state}, nil, a, b)
		win := 0
		for i, c := range got {
			if c.rel.ID == other {
				win = i
			}
		}
		if tc.want == 0 {
			win = 0
		}
		res := s.resolutionSkipping(core.RatingKey(1), got, win, nil, false, func(candidate) bool { return false })
		if res.CacheTier != tc.want {
			t.Fatalf("state %+v: Resolution.CacheTier=%d, want %d", tc.state, res.CacheTier, tc.want)
		}
	}
}

// The Hunter x Hunter shape: two accepted usenet 1080p copies, the second
// press answered from cached search results, no viewer preference. The copy
// that is complete in the segment cache is chosen although the other scores
// higher, and the Resolution carries tier 2.
func TestResolveChoosesCompleteCopyFromCachedSearch(t *testing.T) {
	a := rel("remux", "The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP", 20000)
	b := rel("web", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000)
	idx := &fakeIndexer{releases: []core.Release{a, b}}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	state := map[string]st{}
	var mu sync.Mutex
	s.SetLocalCacheState(func(id string) (int64, int64, time.Time) {
		mu.Lock()
		defer mu.Unlock()
		v := state[id]
		return v.bytes, v.size, v.played
	})
	req := core.ResolveRequest{Title: matrixTitle(), Client: webCaps()}
	base, err := s.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if base.CacheTier != 0 {
		t.Fatalf("empty cache gave tier %d", base.CacheTier)
	}
	other := "web"
	if base.Release.ID == "web" {
		other = "remux"
	}
	mu.Lock()
	state[other] = full
	state[base.Release.ID] = st{bytes: 100, size: 1000, played: recently}
	mu.Unlock()
	searches := idx.searches.Load()
	got, err := s.Resolve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if idx.searches.Load() != searches {
		t.Skip("second press searched again; not the cached-results shape")
	}
	if got.Release.ID != other || got.CacheTier != 2 {
		t.Fatalf("chose %s tier %d, want the complete copy %s at tier 2", got.Release.ID, got.CacheTier, other)
	}
}

// Tier 1 goes only to a copy that passes the gates, and once over the whole
// list: a below-score copy played more recently does not take it from an
// eligible one.
func TestCacheTierOneOnlyAmongGatePassers(t *testing.T) {
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	state := map[string]st{
		"eligible": {bytes: 100, size: 1000, played: longAgo},
		"below":    {bytes: 100, size: 1000, played: recently},
		"fallback": {bytes: 100, size: 1000, played: recently},
		"lang":     {bytes: 100, size: 1000, played: recently},
	}
	s.SetLocalCacheState(func(id string) (int64, int64, time.Time) { v := state[id]; return v.bytes, v.size, v.played })
	mk := func(id string) candidate { return candidate{rel: rel(id, "x", 1), langOK: true} }
	cands := []candidate{mk("below"), mk("fallback"), mk("lang"), mk("eligible")}
	cands[0].belowScore = true
	cands[1].fallback = true
	cands[2].langOK = false
	s.assignCacheTiers(cands)
	for i, want := range []int{0, 0, 0, 1} {
		if cands[i].cacheTier != want {
			t.Fatalf("tiers %d %d %d %d, want 0 0 0 1", cands[0].cacheTier, cands[1].cacheTier, cands[2].cacheTier, cands[3].cacheTier)
		}
	}
}

// Between two copies below the score floor the cache tier does not override
// the closer-to-floor ordering; between two below-floor-quality copies the
// taller one stays first.
func TestPrioritizeOwnerTracksTierKeepsFallbackHeightAndCounted(t *testing.T) {
	mk := func(id string, tier, counted, height int) candidate {
		return candidate{rel: rel(id, "x", 1), langOK: true, cacheTier: tier, counted: counted, keys: rankKeys{height: height}}
	}
	below := []candidate{mk("high", 0, 5, 0), mk("cached", 2, 3, 0)}
	below[0].belowScore, below[1].belowScore = true, true
	prioritizeOwnerTracks(below)
	if below[0].rel.ID != "high" {
		t.Fatalf("cached copy crossed the counted ordering: %v", ids(below))
	}
	fb := []candidate{mk("tall", 0, 0, 720), mk("cachedShort", 2, 0, 480)}
	fb[0].fallback, fb[1].fallback = true, true
	prioritizeOwnerTracks(fb)
	if fb[0].rel.ID != "tall" {
		t.Fatalf("cached copy crossed the fallback height ordering: %v", ids(fb))
	}
}

// One copy has its original audio confirmed by a probe (trackPreference 4);
// the complete copy's untagged name only assumes it (2). The cache tier decides between two copies
// with acceptable original audio, never lifts a known-wrong-audio copy, and
// leaves the order alone when nothing is cached.
func TestCacheTierDecidesConfirmedVsAssumedOriginal(t *testing.T) {
	confirmed := candidate{rel: core.Release{ID: "confirmed"}, trackPreference: confirmedOriginalPreference, cacheTier: 1, langOK: true}
	assumed := candidate{rel: core.Release{ID: "assumed"}, trackPreference: assumedOriginalPreference, cacheTier: 2, langOK: true}
	wrong := candidate{rel: core.Release{ID: "dub"}, trackPreference: 0, cacheTier: 2, langOK: true}

	if !compareCandidates(assumed, confirmed) || compareCandidates(confirmed, assumed) {
		t.Fatal("complete copy with assumed original audio should rank before a partial confirmed one")
	}
	if compareCandidates(wrong, confirmed) {
		t.Fatal("a cached copy known to lack the wanted audio must not win")
	}
	c0, a0 := confirmed, assumed
	c0.cacheTier, a0.cacheTier = 0, 0
	if !compareCandidates(c0, a0) {
		t.Fatal("with nothing cached, confirmed original audio must still lead")
	}

	list := []candidate{confirmed, wrong, assumed}
	prioritizeOwnerTracks(list)
	if got := ids(list); got[0] != "assumed" || got[len(got)-1] != "dub" {
		t.Fatalf("prioritizeOwnerTracks order %v, want assumed first and the dub last", got)
	}
	if weakerPlaybackPreference(assumed, confirmed) {
		t.Fatal("playback history of the complete copy treated as weaker than a partial confirmed lead")
	}
}

// A cached copy keeps its tier only at the tallest height among the eligible
// copies (a played 1080p must not beat a clean 2160p).
func heightCands() []candidate {
	mk := func(id string, h int) candidate {
		return candidate{rel: rel(id, "x", 1), langOK: true, keys: rankKeys{height: h}}
	}
	return []candidate{mk("p1080", 1080), mk("p2160", 2160)}
}

func tierService(t *testing.T, state map[string]st) *Service {
	t.Helper()
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	t.Cleanup(func() { _ = s.Close() })
	s.SetLocalCacheState(func(id string) (int64, int64, time.Time) { v := state[id]; return v.bytes, v.size, v.played })
	return s
}

func TestCacheTierHeightRule(t *testing.T) {
	partial := st{bytes: 100, size: 1000, played: recently}
	t.Run("a taller eligible copy removes tier 1", func(t *testing.T) {
		s := tierService(t, map[string]st{"p1080": partial})
		c := heightCands()
		s.assignCacheTiers(c)
		if c[0].cacheTier != 0 || c[1].cacheTier != 0 {
			t.Fatalf("tiers %d %d, want 0 0", c[0].cacheTier, c[1].cacheTier)
		}
	})
	t.Run("an ineligible taller copy keeps tier 1", func(t *testing.T) {
		for name, mut := range map[string]func(*candidate){
			"fallback": func(c *candidate) { c.fallback = true },
			"lang":     func(c *candidate) { c.langOK = false },
		} {
			s := tierService(t, map[string]st{"p1080": partial})
			c := heightCands()
			mut(&c[1])
			s.assignCacheTiers(c)
			if c[0].cacheTier != 1 {
				t.Fatalf("%s: tier %d, want 1", name, c[0].cacheTier)
			}
		}
	})
	t.Run("same height keeps the old rule", func(t *testing.T) {
		s := tierService(t, map[string]st{"b": partial})
		mk := func(id string) candidate {
			return candidate{rel: rel(id, "x", 1), langOK: true, keys: rankKeys{height: 2160}}
		}
		c := []candidate{mk("a"), mk("b")}
		s.assignCacheTiers(c)
		if c[0].cacheTier != 0 || c[1].cacheTier != 1 {
			t.Fatalf("tiers %d %d, want 0 1", c[0].cacheTier, c[1].cacheTier)
		}
		prioritizeOwnerTracks(c)
		if c[0].rel.ID != "b" {
			t.Fatalf("cached copy not first: %v", ids(c))
		}
	})
	t.Run("a full shorter copy gets no tier 2", func(t *testing.T) {
		s := tierService(t, map[string]st{"p1080": full})
		c := heightCands()
		s.assignCacheTiers(c)
		if c[0].cacheTier != 0 {
			t.Fatalf("tier %d, want 0", c[0].cacheTier)
		}
	})
	t.Run("height 0 candidates are unchanged", func(t *testing.T) {
		s := tierService(t, map[string]st{"x": full, "y": partial})
		mk := func(id string) candidate { return candidate{rel: rel(id, "x", 1), langOK: true} }
		c := []candidate{mk("x"), mk("y")}
		s.assignCacheTiers(c)
		if c[0].cacheTier != 2 || c[1].cacheTier != 1 {
			t.Fatalf("tiers %d %d, want 2 1", c[0].cacheTier, c[1].cacheTier)
		}
	})
}

// End to end through rankCandidates: a played, partly cached 1080p copy gets no
// tier next to a 2160p one and the order stays the uncached order, and the cached one still leads at equal height.
func TestCacheTierHeightRuleRanking(t *testing.T) {
	a := rel("p1080", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4000)
	b := rel("p2160", "The.Signal.1999.2160p.WEB-DL.AAC2.0.H265-GRP", 12000)
	mut := func(_ *Service, p *core.QualityProfile) { p.MaxHeight = 2160 }
	got := rankWithTiers(t, map[string]st{"p1080": {bytes: 100, size: 1000, played: recently}}, mut, a, b)
	if len(got) != 2 {
		t.Fatalf("cands=%v", ids(got))
	}
	base := rankWithTiers(t, nil, mut, a, b)
	if got[0].cacheTier != 0 || got[1].cacheTier != 0 || got[0].rel.ID != base[0].rel.ID {
		t.Fatalf("order %v tiers %d %d, want the uncached order %v", ids(got), got[0].cacheTier, got[1].cacheTier, ids(base))
	}
	c := rel("c2160", "The.Signal.1999.2160p.WEB-DL.AAC2.0.H265-OTHER", 12100)
	got = rankWithTiers(t, map[string]st{"c2160": {bytes: 100, size: 1000, played: recently}}, mut, b, c)
	if got[0].rel.ID != "c2160" || got[0].cacheTier != 1 {
		t.Fatalf("cached 2160p not first: %v tier %d", ids(got), got[0].cacheTier)
	}
}

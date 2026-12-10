package resolver

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

type entryFixture struct {
	AnimeIDs
	generation uint64
	rows       []animemap.Entry
	reads      atomic.Int32
}

func (f *entryFixture) EntriesCached(req core.SearchRequest) ([]animemap.Entry, uint64) {
	f.reads.Add(1)
	if req.EffectiveEpisodeOrder().Kind != core.OrderAired {
		return nil, 0
	}
	return f.rows, f.generation
}

func TestAnimeEntryNames(t *testing.T) {
	for _, tc := range []struct {
		series, short, sequel, name string
		season, abs                 int
		want                        bool
	}{
		{"Made in Abyss", "", "Golden City", "Made in Abyss S02E01 [1080p]", 2, 14, true},
		{"Made in Abyss", "", "Golden City", "[SubsPlease] Made in Abyss - 14 (1080p)", 2, 14, true},
		{"Mushoku Tensei: Jobless Reincarnation", "Mushoku Tensei", "Mushoku Tensei II", "Mushoku Tensei: Jobless Reincarnation S02E01 [1080p]", 2, 24, true},
		{"Mushoku Tensei: Jobless Reincarnation", "Mushoku Tensei", "Mushoku Tensei II", "Mushoku Tensei - 24 [1080p]", 2, 24, true},
		{"Mushoku Tensei", "", "Mushoku Tensei II", "Mushoku Tensei II - 01", 1, 1, false},
		{"Mushoku Tensei", "", "Mushoku Tensei II", "Mushoku Tensei II - Episode 01 - The Brokenhearted Mage [1080p]", 1, 1, false},
		{"Mushoku Tensei", "", "Mushoku Tensei II", "Mushoku Tensei [1080p]", 1, 1, false},
		{"Mushoku Tensei", "", "Mushoku Tensei II", "[X] Mushoku Tensei Isekai Ittara Honki Dasu - 01", 1, 1, true},
		{"Mushoku Tensei", "", "Mushoku Tensei II", "Mushoku Tensei II - Episode 01", 1, 1, false},
		{"Made in Abyss", "", "Golden City", "Golden City German S01E01", 1, 1, false},
		{"Re:ZERO", "", "Second season", "Each One's Promise English S01E01", 1, 1, true},
		{"Re:ZERO", "", "Second season", "[X] Re Zero kara Hajimeru Isekai Seikatsu - 01", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := core.Title{
				Type: core.TypeEpisode, ShowTitle: tc.series, Season: tc.season, Episode: 1, AbsoluteEpisode: tc.abs,
				Keywords: []string{"anime"}, ShowIDs: core.IDs{TMDB: 1},
				ShowAlternativeTitles: []string{tc.short, tc.sequel, "Each One's Promise"},
			}
			svc := Service{animeIDs: &entryFixture{rows: []animemap.Entry{
				{Kind: "TV", Season: 1, Names: []string{tc.series, tc.short, "Re Zero kara Hajimeru Isekai Seikatsu", "Mushoku Tensei Isekai Ittara Honki Dasu"}},
				{Kind: "TV", Season: 2, Names: []string{tc.sequel}},
			}}}
			req := svc.withAnimeNames(searchRequestFor(&title), &title)
			r := withParsed(core.Release{Name: tc.name, TitleIDs: req.IDs, Protocol: core.ProtocolTorrent})
			reason := rejectIdentityMetadata(r, &title, req, "en-US", nil, true)
			if (reason == "") != tc.want {
				t.Fatalf("reason %q", reason)
			}
		})
	}
}

func TestAnimeAmbiguousMapping(t *testing.T) {
	tv := animemap.Entry{Season: 1, Kind: "TV", IDs: map[string]int64{"anidb": 1}, Names: []string{"Alias"}}
	for _, rows := range [][]animemap.Entry{
		{tv, {Season: 1, Kind: "TV", IDs: map[string]int64{"mal": 2}}},
		{tv, {Season: 1, Kind: "TV", IDs: map[string]int64{"anidb": 1, "mal": 2}}, {Season: 1, Kind: "TV", IDs: map[string]int64{"anidb": 1, "mal": 3}}},
		{tv, {Season: 1, Kind: "ONA"}},
		{{Season: 1, Kind: "TV", EpisodeCount: 24}, {Season: 1, Kind: "TV", Offset: 11, EpisodeCount: 12}},
	} {
		rows = append(rows, animemap.Entry{Season: 2, Kind: "TV", Names: []string{"Sibling"}})
		title := core.Title{Type: core.TypeEpisode, Season: 1, Episode: 12, ShowTitle: "Series", Keywords: []string{"anime"}}
		s := Service{animeIDs: &entryFixture{rows: rows}}
		req := s.withAnimeNames(searchRequestFor(&title), &title)
		if req.AnimeNames() != nil {
			t.Fatalf("ambiguous entries admitted: %+v", rows)
		}
	}
}

func TestAnimeSiblingKindsAndAddonNames(t *testing.T) {
	for _, kind := range []string{"OVA", "MOVIE", "SPECIAL"} {
		title := core.Title{Type: core.TypeEpisode, Season: 1, Episode: 1, ShowTitle: "Series", Keywords: []string{"anime"}}
		s := Service{animeIDs: &entryFixture{rows: []animemap.Entry{{Season: 1, Kind: "TV"}, {Season: 1, Kind: kind, Names: []string{"Side Story"}}}}}
		req := s.withAnimeNames(searchRequestFor(&title), &title)
		good, bad := "Series S01E01", "Side Story S01E01"
		for _, fields := range [][3]string{{"Demon Slayer S01E01", good, good}, {good, "Unrelated Pack", "Episode 01.mkv"}} {
			r := withParsed(core.Release{Name: good})
			r.Name, r.TorrentName, r.FileName = fields[0], fields[1], fields[2]
			base := rejectIdentity(r, &title, searchRequestFor(&title), "en-US")
			if got := rejectIdentity(r, &title, req, "en-US"); base != "" || got != base {
				t.Errorf("%v: base=%q mapped=%q", fields, base, got)
			}
		}
		for _, fields := range [][3]string{{bad, good, good}, {good, bad, good}, {good, good, bad}} {
			r := withParsed(core.Release{Name: good})
			r.Name, r.TorrentName, r.FileName = fields[0], fields[1], fields[2]
			if rejectIdentity(r, &title, req, "en-US") == "" {
				t.Fatalf("%s accepted %v", kind, fields)
			}
		}
	}
}

func TestAnimeStemlessScope(t *testing.T) {
	title := core.Title{Type: core.TypeEpisode, ShowTitle: "Mushoku Tensei", Season: 1, Episode: 1, Title: "Jobless Reincarnation", ShowIDs: core.IDs{IMDB: "tt1234567"}, Keywords: []string{"anime"}}
	svc := Service{animeIDs: &entryFixture{rows: []animemap.Entry{{Kind: "TV", Season: 1, Names: []string{title.ShowTitle}}}}}
	req := svc.withAnimeNames(searchRequestFor(&title), &title)
	for _, tc := range []struct {
		name        string
		scope, want bool
	}{
		{"S01E01-Jobless Reincarnation [911C3607]", true, true},
		{"S01E01-Jobless Reincarnation [911C3607]", false, false},
		{"S01E01-Jobless Reincarnation [1080p].mp4", true, true},
		{"S01E01-The Brokenhearted Mage [911C3607]", true, false},
		{"S02E01-Jobless Reincarnation [911C3607]", true, false},
		{"S01E01", true, true},
		{"S01E01", false, false},
		{"S01E02", true, false},
		{"S01E01E02", true, false},
	} {
		r := withParsed(core.Release{Name: tc.name, TitleIDs: req.IDs, TitleIDsEchoed: true})
		if tc.scope {
			r.StremioEpisodeIMDb = req.IDs.IMDB
		}
		var idOnly bool
		if reason := checkIdentityMetadata(r, &title, req, "en-US", nil, false, &idOnly); (reason == "") != tc.want || idOnly != (tc.scope && tc.name == "S01E01") {
			t.Errorf("%s scope=%v idOnly=%v: %q", tc.name, tc.scope, idOnly, reason)
		}
	}
}

type countingFetch struct{ calls atomic.Int32 }

func (f *countingFetch) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return nil, errors.New("unexpected fetch")
}

func TestMappedAnimePlayAndRememberedStayOffline(t *testing.T) {
	for _, stale := range []bool{false, true} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "animemap-v1.json"), []byte(`{"version":1,"savedAt":1,"shows":{"456":[{"season":1,"kind":"TV","ids":{"mal":1},"names":["Mapped Alias"]}]}}`), 0600); err != nil {
			t.Fatal(err)
		}
		transport := new(countingFetch)
		client := &http.Client{Transport: transport}
		var titles, verified atomic.Int32
		svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: animemap.New(animemap.Options{CacheDir: dir, Client: client}), SeaDexClient: client,
			ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
				titles.Add(1)
				return core.IDs{TMDB: 456}, nil
			},
			VerifyTitleIDs: func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error) {
				verified.Add(1)
				return TitleIDVerified, nil
			},
		})
		title := metadataEpisode()
		title.Key = core.EpisodeKey(456, 1, 1)
		title.Season, title.Episode = 1, 1
		title.Keywords = []string{"anime"}
		ctx := core.WithExplicitPlay(t.Context())
		req := svc.searchRequest(ctx, title)
		// Isolate pre-existing SeaDex refreshes from identity work.
		svc.seaDexKeys[seaDexLookupKey(req)] = seaDexKeyCache{updatedAt: svc.now()}
		conflict := withParsed(rel("conflict", "Los Simpson S01E01 1080p", 1500))
		conflict.TitleIDs = core.IDs{TMDB: 999}
		mapped := withParsed(rel("mapped", "Mapped Alias S01E01 1080p", 1500))
		mapped.TitleIDs = conflict.TitleIDs
		alias := withParsed(rel("unknown", "Unrelated Series S01E01 1080p", 1500))
		rows := []core.Release{conflict, mapped, alias}
		if stale {
			old := svc.now().Add(-365 * 24 * time.Hour)
			svc.storeTitleIDVerdict(makeTitleIDCacheKey(core.TypeShow, conflict.TitleIDs, req.IDs), TitleIDVerified, old)
			svc.storeReleaseTitleMem(svc.releaseTitleKey(alias, req), req.IDs, old, true, old)
		}
		caps := webCaps()
		profile := SelectProfile(testCfg().Quality, caps, nil)
		_, _, err := svc.rankCandidates(ctx, core.ResolveRequest{Title: title, Client: caps}, req, profile, rows, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if svc.RememberedReleaseAllowed(ctx, title, conflict) || svc.RememberedReleaseAllowed(ctx, title, mapped) {
			t.Fatal("remembered conflicting ID accepted")
		}
		svc.prepareReleaseTitles(ctx, title, req, rows)
		svc.prepareReleaseTitlesLastResort(ctx, title, req, rows)
		svc.warmReleaseTitlesForSearch(title, req, rows)
		svc.queueReleaseTitleWarm(title, req, rows)
		if err := svc.flushReleaseTitleWarm(ctx); err != nil {
			t.Fatal(err)
		}
		if err := svc.flushSeaDex(ctx); err != nil {
			t.Fatal(err)
		}
		if titles.Load() != 0 || verified.Load() != 0 || transport.calls.Load() != 0 {
			t.Fatalf("stale=%v fetches=%d titles=%d verifications=%d", stale, transport.calls.Load(), titles.Load(), verified.Load())
		}
		now := svc.now()
		svc.storeTitleIDVerdict(makeTitleIDCacheKey(core.TypeShow, conflict.TitleIDs, req.IDs), TitleIDVerified, now)
		svc.storeReleaseTitleMem(svc.releaseTitleKey(alias, req), req.IDs, now.Add(time.Hour), true, now)
		got := svc.applyVerifiedTitleIDs(conflict, title, req)
		if got.TitleIDs == req.IDs || svc.metadataTitleMatches(alias, req) {
			t.Fatalf("mapped request used fresh cached ID evidence: %+v", got)
		}
		svc.clearReleaseTitlesMem()
		conflict.TitleIDs.TMDB++
		rows = []core.Release{conflict}
		req.Anime = false
		svc.prepareTitleIDVerifications(ctx, title, req, "en-US", rows)
		svc.prepareReleaseTitles(ctx, title, req, []core.Release{alias})
		if verified.Load() == 0 || titles.Load() == 0 {
			t.Fatal("ordinary lookup controls did not fire")
		}
		svc.Close()
	}
}

func TestUnmappedAnimeKeepsBaseLookups(t *testing.T) {
	// Exercise foreground title lookups, the warm worker and conflicting-ID
	// verification on independent cache keys, so each counter has a positive control.
	run := func(anime bool, entries []animemap.Entry) [2]int32 {
		var titles, verified atomic.Int32
		s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: &entryFixture{rows: entries},
			ReleaseTitleIDs: func(context.Context, core.MediaType, string) (core.IDs, error) {
				titles.Add(1)
				return core.IDs{TMDB: 456}, nil
			},
			VerifyTitleIDs: func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error) {
				verified.Add(1)
				return TitleIDVerified, nil
			},
		})
		defer s.Close()
		title := metadataEpisode()
		if anime {
			title.Keywords = []string{"anime"}
		}
		req := s.withAnimeNames(searchRequestFor(title), title)
		if req.AnimeNames() != nil {
			t.Fatal("unexpected mapped names")
		}
		r := withParsed(core.Release{Name: "Los Simpson S07E03", TitleIDs: core.IDs{TMDB: 999}})
		if !s.RememberedReleaseAllowed(t.Context(), title, r) {
			t.Fatal("verified conflict was not recovered")
		}
		s.prepareReleaseTitles(t.Context(), title, req, []core.Release{withParsed(core.Release{Name: "Localized Series S07E03"})})
		s.warmReleaseTitlesForSearch(title, req, []core.Release{withParsed(core.Release{Name: "Another Translation S07E03"})})
		if err := s.flushReleaseTitleWarm(t.Context()); err != nil {
			t.Fatal(err)
		}
		return [2]int32{titles.Load(), verified.Load()}
	}
	base := run(false, nil)
	if base != [2]int32{2, 1} {
		t.Fatalf("base lookups %v", base)
	}
	for _, rows := range [][]animemap.Entry{nil, {{Kind: "TV", Season: 7}}} {
		if got := run(true, rows); got != base {
			t.Errorf("entries=%v lookups=%v base=%v", rows, got, base)
		}
	}
}

func TestAnimeMenuRefresh(t *testing.T) {
	mapper := &entryFixture{rows: []animemap.Entry{{Kind: "TV", Season: 7, Names: []string{"Localized Series"}}, {Kind: "TV", Season: 8}}}
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapper})
	defer s.Close()
	title := metadataEpisode()
	title.Keywords = []string{"anime"}
	req := core.ResolveRequest{Title: title, Client: webCaps()}
	req.Client.Protocol = "vela"
	profile := SelectProfile(testCfg().Quality, req.Client, nil)
	search := s.searchRequest(t.Context(), title)
	old, ok := s.versionRankingKey(req, search, profile, "")
	if !ok {
		t.Fatal("ranking disabled")
	}
	s.cacheDetailVariants(req, 1, true, []core.ReleaseVariant{{ID: "cached"}})
	if len(s.cachedSlotMenu(req, 1)) != 1 {
		t.Fatal("menu did not warm")
	}
	r := withParsed(core.Release{Name: "Localized Series S07E03 [1080p]"})
	if reason := rejectIdentity(r, title, search, "en-US"); reason != "" {
		t.Fatal(reason)
	}
	mapper.generation++
	mapper.rows[0].Names, mapper.rows[1].Names = nil, mapper.rows[0].Names
	search = s.searchRequest(t.Context(), title)
	if reason := rejectIdentity(r, title, search, "en-US"); reason == "" {
		t.Fatal("Play admitted stale entry")
	}
	key, ok := s.versionRankingKey(req, search, profile, "")
	if !ok || key == old || len(s.cachedSlotMenu(req, 1)) != 0 {
		t.Fatal("stale menu or ranking after mapping change")
	}
}

func TestOrdinaryRequestWireSchema(t *testing.T) {
	mapper := new(entryFixture)
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapper})
	defer svc.Close()
	title := metadataEpisode()
	svc.withAnimeNames(searchRequestFor(title), title)
	if _, err := svc.detailVariantKey(core.ResolveRequest{Title: title}, 1, true); err != nil {
		t.Fatal(err)
	}
	if mapper.reads.Load() != 0 {
		t.Fatal("ordinary request read the anime map")
	}
	// Gob includes exported fields even when tagged json:"-" or zero.
	// Compare the wire field count with integration/040, and check the actual
	// encoder ignores entry decisions when computing an ordinary menu key.
	req := searchRequestFor(metadataEpisode())
	fields := 0
	for _, f := range reflect.VisibleFields(reflect.TypeOf(req)) {
		if f.IsExported() {
			fields++
		}
	}
	if fields != 38 {
		t.Fatalf("ordinary request wire fields = %d, want 38", fields)
	}
	var a, b bytes.Buffer
	if err := gob.NewEncoder(&a).Encode(req); err != nil {
		t.Fatal(err)
	}
	req = req.WithAnimeNames(&core.AnimeEntryNames{Generation: 1})
	if err := gob.NewEncoder(&b).Encode(req); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("entry identity changed ordinary gob bytes")
	}
}

func TestAnimeColdCatalogue(t *testing.T) {
	title := metadataEpisode()
	title.Keywords = []string{"anime"}
	title.ShowTitle = "My Hero Academia"
	title.ShowAlternativeTitles = []string{"MHA", "Each One's Promise"}
	req := searchRequestFor(title)
	for _, tc := range []struct {
		name string
		want bool
	}{{"MHA", true}, {"Los Simpson", false}, {"The Simpsons", true}, {"Each One's Promise German", true}, {"Each One's Promise", true}} {
		r := withParsed(core.Release{Name: tc.name + " S07E03 [1080p]"})
		if reason := rejectIdentity(r, title, req, "en-US"); (reason == "") != tc.want {
			t.Errorf("%s: %q", tc.name, reason)
		}
	}
}

func TestAnimeOrdinaryTitleForms(t *testing.T) {
	checkAnimeForms(t, func(req core.SearchRequest, title *core.Title, alias string) core.SearchRequest {
		rows := []animemap.Entry{{Kind: "TV", Season: title.Season, Names: []string{title.ShowTitle}}, {Kind: "OVA", Names: []string{"Side Story"}}}
		if title.Episode == 12 {
			rows[0].Names = append(rows[0].Names, alias)
			rows = append(rows, animemap.Entry{Kind: "TV", Season: 1, Offset: 11, Names: []string{"Second Cour"}})
		}
		svc := Service{animeIDs: &entryFixture{rows: rows}}
		return svc.withAnimeNames(req, title)
	})
}

func TestAnimeTargetPrecedence(t *testing.T) {
	req := core.SearchRequest{Anime: true, Type: core.TypeEpisode, Season: 2, Episode: 1}
	a := animemap.Entry{Fribb: true, Season: 2, Kind: "TV", IDs: map[string]int64{"mal": 1}, Names: []string{"Primary"}}
	xml := animemap.Entry{Season: 2, Kind: "TV", IDs: map[string]int64{"anidb": 2}, Names: []string{"XML"}}
	s := Service{animeIDs: &entryFixture{rows: []animemap.Entry{xml, a}}}
	if got := s.withAnimeNames(req, nil).AnimeNames(); got == nil {
		t.Fatal("lower tier shadowed authoritative row")
	}
	duplicate := xml
	duplicate.IDs = a.IDs
	s.animeIDs = &entryFixture{rows: []animemap.Entry{a, duplicate}}
	if yes, _ := s.withAnimeNames(req, nil).AnimeNames().Match(core.ReleaseInfo{Title: "XML"}, req); !yes {
		t.Fatal("lost the XML spelling of the same identified entry")
	}
	duplicate.IDs = map[string]int64{"mal": 1, "anidb": 2}
	conflict := duplicate
	conflict.IDs = map[string]int64{"mal": 1, "anidb": 3}
	if got := targetEntries([]animemap.Entry{duplicate, a, conflict}, req); len(got) != 1 || !got[0].Fribb {
		t.Fatal("contradictory XML evidence displaced the authoritative entry")
	}
	ona := a
	ona.Kind, ona.Offset = "ONA", 4
	req.Episode = 6
	if got := targetEntries([]animemap.Entry{a, ona}, req); len(got) != 1 || got[0].Kind != "TV" {
		t.Fatal("later ONA displaced the mapper's TV tier")
	}
	bridge := a
	bridge.IDs = map[string]int64{"mal": 1, "anidb": 2}
	xml.Fribb = true
	s.animeIDs = &entryFixture{rows: []animemap.Entry{a, xml, bridge}}
	names := s.withAnimeNames(req, nil).AnimeNames()
	if names == nil {
		t.Fatal("connected IDs declined")
	}
	if allowed, _ := names.Match(core.ReleaseInfo{Title: "XML"}, req); !allowed {
		t.Fatal("lost tied name")
	}
}

// These literal pairs have no match in integration/040 without a catalogue
// alias. The spelling in the target mapping independently supplies evidence.
func TestAnimeEntryExtendsOrdinaryTitles(t *testing.T) {
	for _, tc := range []struct {
		series, entry, release string
		season                 int
	}{
		{"Frieren: Beyond Journey's End", "Frieren", "Frieren S01E01", 1},
		{"Dr. STONE", "Doctor Stone", "Doctor.Stone.S01E01", 1},
		{"Show", "Show 2", "Show 2 - 01", 2},
	} {
		title := core.Title{Type: core.TypeEpisode, ShowTitle: tc.series, Season: tc.season, Episode: 1, AbsoluteEpisode: 1, Keywords: []string{"anime"}}
		req := searchRequestFor(&title)
		s := Service{animeIDs: &entryFixture{rows: []animemap.Entry{{Season: tc.season, Kind: "TV", Names: []string{tc.entry}}}}}
		r := withParsed(core.Release{Name: tc.release})
		if rejectIdentity(r, &title, req, "en-US") == "" || rejectIdentity(r, &title, s.withAnimeNames(req, &title), "en-US") != "" {
			t.Errorf("expected target-only spelling %q", tc.release)
		}
	}
}

func TestAnimeNoUsableNamesKeepsIDPaths(t *testing.T) {
	title := metadataEpisode()
	title.Keywords = []string{"anime"}
	title.ShowAlternativeTitles = []string{"Each One's Promise", "Mushoku Tensei II"}
	req := searchRequestFor(title)
	rows := []animemap.Entry{{Season: 7, Kind: "TV", Names: []string{"Mapped"}}}
	for _, tc := range []struct {
		name    string
		entries []animemap.Entry
		order   string
	}{
		{"absent", nil, ""}, {"legacy", []animemap.Entry{{Season: 7, Kind: "TV"}}, ""}, {"unmapped", []animemap.Entry{{Season: 1, Kind: "TV", Names: []string{"Other"}}}, ""},
		{"whole series", []animemap.Entry{{Season: -1, Kind: "TV", Names: []string{"Mapped"}}}, ""},
		{"ambiguous", append(slices.Clone(rows), rows[0]), ""}, {"DVD", rows, core.OrderDVD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Service{animeIDs: &entryFixture{rows: tc.entries}}
			plain := req
			plain.EpisodeOrder.Kind = tc.order
			enriched := s.withAnimeNames(plain, title)
			if enriched.AnimeNames() != nil {
				t.Fatal("unexpected entry decision")
			}
			for _, r := range []core.Release{
				{Name: "Each One's Promise S07E03"}, {Name: "Mushoku Tensei II S07E03"},
				{Name: "Unrelated Localized Alias S07E03", TitleIDs: req.IDs},
				{Name: "S07E03", StremioEpisodeIMDb: req.IDs.IMDB}, {Name: "Los Simpson [1080p]", StremioEpisodeIMDb: req.IDs.IMDB},
			} {
				r = withParsed(r)
				want := rejectIdentity(r, title, plain, "en-US")
				if got := rejectIdentity(r, title, enriched, "en-US"); got != want {
					t.Errorf("%s: base=%q mapped=%q", r.Name, want, got)
				}
			}
		})
	}
}

func TestAnimeNonDistinctiveSibling(t *testing.T) {
	frieren := core.Title{ShowTitle: "Frieren: Beyond Journey's End", ShowOriginalTitle: "葬送のフリーレン", ShowAlternativeTitles: []string{"Sousou no Frieren", "Frieren"}, Season: 2, Episode: 1, AbsoluteEpisode: 29}
	mushoku := core.Title{ShowTitle: "Mushoku Tensei: Jobless Reincarnation", ShowAlternativeTitles: []string{"Mushoku Tensei"}, Season: 1, Episode: 12, AbsoluteEpisode: 12}
	show := core.Title{ShowTitle: "My Show", Season: 1, Episode: 1}
	k := core.Title{ShowTitle: "K Project", ShowAlternativeTitles: []string{"K"}, Season: 2, Episode: 1}
	frierenRows := []animemap.Entry{
		{Kind: "TV", Season: 1, Names: frieren.ShowAlternativeTitles},
		{Kind: "TV", Season: 2, Names: []string{"Sousou no Frieren 2nd Season"}},
	}
	uncatalogued := frieren
	uncatalogued.ShowAlternativeTitles = nil
	mushokuRows := []animemap.Entry{
		{Kind: "TV", Season: 1, Names: []string{mushoku.ShowTitle, "Mushoku Tensei"}},
		{Kind: "TV", Season: 1, Offset: 11, Names: []string{"Mushoku Tensei Part 2"}},
		{Kind: "OVA", Names: []string{"Mushoku Tensei OVA", "Mushoku Tensei"}},
	}
	// Removing just the opening entry's short name leaves the flat alias and
	// OVA in place. The OVA must then supply a positive sibling match.
	withoutShort := slices.Clone(mushokuRows)
	withoutShort[0].Names = []string{mushoku.ShowTitle}
	title := mushoku
	title.Type, title.Keywords = core.TypeEpisode, []string{"anime"}
	service := Service{animeIDs: &entryFixture{rows: withoutShort}}
	req := service.withAnimeNames(searchRequestFor(&title), &title)
	r := withParsed(core.Release{Name: "[SubsPlease] Mushoku Tensei - 12 (1080p)"})
	if got := rejectIdentity(r, &title, req, "en-US"); got != "anime title names sibling: Mushoku Tensei" {
		t.Fatalf("without opening-entry ownership: %q", got)
	}
	// The inner file is not title evidence. Its alias is also owned by
	// another cour, even when the two records use different spellings.
	showRows := []animemap.Entry{
		{Kind: "TV", Season: 1, Names: []string{"My Show"}},
		{Kind: "ONA", Season: 1, Offset: 11, Names: []string{"Northern Arc Part II"}},
		{Kind: "OVA", Names: []string{"My Show OVA", "Special", "Second season", "OVA", "K", "Northern Arc Pt 2"}},
	}
	for _, tc := range []struct {
		title      core.Title
		rows       []animemap.Entry
		name, file string
	}{
		{frieren, frierenRows, "[SubsPlease] Sousou no Frieren S02E01 (1080p)", ""},
		{frieren, frierenRows, "Frieren S02E01", ""},
		{frieren, frierenRows, "[SubsPlease] Sousou no Frieren - 29 (1080p)", ""},
		{uncatalogued, frierenRows, "Frieren Beyond Journey's End S02E01", "Sousou no Frieren S01E01.mkv"},
		{mushoku, mushokuRows, "[SubsPlease] Mushoku Tensei - 12 (1080p)", ""},
		{show, showRows, "My Show S01E01 [1080p]", "Special - S01E01.mkv"},
		{show, showRows, "My Show S01E01 [1080p]", "Second season - S01E01.mkv"},
		{show, showRows, "My Show S01E01 [1080p]", "OVA - S01E01.mkv"},
		{show, showRows, "My Show S01E01 [1080p]", "Northern Arc Pt 2 S01E01.mkv"},
		{show, showRows, "My Show S01E01 [1080p]", "K S01E01.mkv"},
		{k, []animemap.Entry{{Kind: "TV", Season: 2, Names: []string{"K: Return of Kings"}}, {Kind: "OVA", Names: []string{"K"}}}, "K S02E01", ""},
	} {
		tc.title.Type, tc.title.Keywords = core.TypeEpisode, []string{"anime"}
		req := searchRequestFor(&tc.title)
		r := withParsed(core.Release{Name: tc.name, FileName: tc.file, Protocol: core.ProtocolTorrent})
		s := Service{animeIDs: &entryFixture{rows: tc.rows}}
		mapped := s.withAnimeNames(req, &tc.title)
		if mapped.AnimeNames() == nil {
			t.Fatal("expected a mapped target")
		}
		if base, got := rejectIdentity(r, &tc.title, req, "en-US"), rejectIdentity(r, &tc.title, mapped, "en-US"); base != "" || got != base {
			t.Errorf("%s %s: base=%q branch=%q", tc.name, tc.file, base, got)
		}
	}
}

func TestAnimeFlatAliasCannotRescueSibling(t *testing.T) {
	for _, tc := range []struct {
		show, alias, kind string
		season            int
	}{
		{"Mushoku Tensei", "Mushoku Tensei II", "TV", 2},
		{"Mushoku Tensei", "Mushoku Tensei: Eris the Goblin Slayer", "OVA", 0},
		{"Made in Abyss", "Made in Abyss: Dawn of the Deep Soul", "MOVIE", 0},
	} {
		title := core.Title{Type: core.TypeEpisode, ShowTitle: tc.show, ShowAlternativeTitles: []string{tc.alias}, ShowIDs: core.IDs{IMDB: "tt1234567"}, Season: 1, Episode: 1, AbsoluteEpisode: 1, Keywords: []string{"anime"}}
		s := Service{animeIDs: &entryFixture{rows: []animemap.Entry{{Kind: "TV", Season: 1, Names: []string{tc.show}}, {Kind: tc.kind, Season: tc.season, Names: []string{tc.alias}}}}}
		req := s.withAnimeNames(searchRequestFor(&title), &title)
		for _, path := range []string{"title", "reported", "cached", "addon", "relabelled", "extra alias"} {
			r := withParsed(core.Release{Name: tc.alias + " - 01 [1080p]"})
			candidate := req
			switch path {
			case "reported":
				r.TitleIDs = req.IDs
			case "addon", "relabelled":
				r.StremioEpisodeIMDb = req.IDs.IMDB
				if path == "relabelled" {
					r.FileName = tc.show + " S01E01.mkv"
					r.Info = withParsed(core.Release{Name: r.FileName}).Info
				}
			case "extra alias":
				candidate.AlternativeTitles = append(slices.Clone(req.AlternativeTitles), "Another translation")
			}
			if got := rejectIdentityMetadata(r, &title, candidate, "en-US", nil, path == "cached"); got != "anime title names sibling: "+tc.alias {
				t.Errorf("%s via %s: %q", tc.alias, path, got)
			}
		}
	}
}

func animeLastResortFixture(t *testing.T) (*core.Title, *animemap.Service, core.Release, core.Release, core.Release) {
	t.Helper()
	title := metadataEpisode()
	title.Key, title.Season, title.Episode = core.EpisodeKey(456, 1, 1), 1, 1
	title.Keywords = []string{"anime"}
	dir := t.TempDir()
	snapshot := `{"version":1,"savedAt":1,"shows":{"456":[{"season":1,"kind":"TV","names":["Mapped Alias"]},{"season":2,"kind":"TV","names":["Distinctive Sequel"]}]}}`
	if err := os.WriteFile(filepath.Join(dir, "animemap-v1.json"), []byte(snapshot), 0600); err != nil {
		t.Fatal(err)
	}
	mapper := animemap.New(animemap.Options{CacheDir: dir, Client: &http.Client{Transport: new(countingFetch)}})
	bare := withParsed(rel("bare", "S01E01", 1500))
	bare.StremioEpisodeIMDb = title.ShowIDs.IMDB
	obfuscated := withParsed(rel("obfuscated", "a78b71c9f356e2a1", 1500))
	obfuscated.Info.Seasons, obfuscated.Info.Episodes = []int{1}, []int{1}
	obfuscated.Protocol, obfuscated.TitleIDs = core.ProtocolUsenet, title.ShowIDs
	named := withParsed(rel("named", "Mapped Alias S01E01 720p WEB-DL", 1200))
	return title, mapper, bare, obfuscated, named
}

func TestAnimeNamelessLastResort(t *testing.T) {
	title, mapper, bare, obfuscated, named := animeLastResortFixture(t)
	req := (&Service{animeIDs: mapper}).withAnimeNames(searchRequestFor(title), title)
	bad := "Distinctive Sequel S01E01"
	for _, fields := range [][3]string{{bad, "", bare.Name}, {bare.Name, bad, ""}, {bare.Name, "", bad}} {
		r := bare
		r.Name, r.TorrentName, r.FileName = fields[0], fields[1], fields[2]
		if reason := rejectIdentity(r, title, req, "en-US"); reason != "anime title names sibling: Distinctive Sequel" {
			t.Errorf("%v: %q", fields, reason)
		}
	}
	for _, profile := range corpusProfiles {
		cfg := corpusConfig(t, profile)
		for _, fallback := range []core.Release{bare, obfuscated} {
			fallback.Info.Height = 720
			for _, pool := range [][]core.Release{{fallback}, {fallback, named}, {named, fallback}} {
				svc := New(&fakeIndexer{releases: pool}, fakeHealth{}, nil, cfg, Options{AnimeIDs: mapper, SeaDexClient: &http.Client{Transport: new(countingFetch)}})
				req := svc.searchRequest(t.Context(), title)
				svc.seaDexKeys[seaDexLookupKey(req)] = seaDexKeyCache{updatedAt: svc.now()}
				got, err := svc.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()})
				want := fallback.ID
				if len(pool) > 1 {
					want = named.ID
				}
				if err != nil || got.Release.ID != want {
					t.Errorf("%s %s pool=%d want %s, resolution=%v err=%v", profile, fallback.ID, len(pool), want, got, err)
				}
				if svc.RememberedReleaseAllowed(t.Context(), title, fallback) {
					t.Error("ID-only release bypassed ranking")
				}
				svc.Close()
			}
		}
	}
}

func TestAnimePartialDiscovery(t *testing.T) {
	title, mapper, _, fast, named := animeLastResortFixture(t)
	fast.Info.Height = 1080
	s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapper})
	defer s.Close()
	ctx := core.WithExplicitPlay(t.Context())
	req := core.ResolveRequest{Title: title, Client: webCaps()}
	search := s.searchRequest(ctx, title)
	s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
	profile := SelectProfile(testCfg().Quality, req.Client, nil)
	p := newSearchPreparation(ctx, s, req, search, profile, "", false)
	defer p.close()
	p.arrived([]core.Release{fast})
	if len(p.ranked) != 0 {
		t.Fatal("ID-only batch reached partial ranking")
	}
	p.first = time.Now().Add(-playStartDeadline)
	p.deferValidation = true
	if len(p.readyResults()) > 0 {
		t.Error("foreground lead handed off")
	}
	p.deferValidation = false
	p.byID[fast.ID] = &candidateCheck{done: closedDone, result: validation{healthy: true}}
	if len(p.readyResults()) > 0 {
		t.Error("healthy partial pool handed off")
	}
	if p.playableArrivedLocked(&sourceRound{}) {
		t.Error("slow source skipped")
	}
	if len(p.overdueResults(ctx)) > 0 {
		t.Error("startup deadline handed off")
	}
	p.arrived([]core.Release{named})
	if len(p.ranked) != 1 || p.ranked[0].rel.ID != named.ID {
		t.Errorf("merged pool still contains the ID-only copy")
	}
}

func TestAnimePartialPoolShortcuts(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	fallback.Info.Height = 1080
	for _, path := range []string{"saved", "feed", "ready-auto", "warm"} {
		t.Run(path, func(t *testing.T) {
			idx := &fakeIndexer{releases: []core.Release{named}}
			cfg := testCfg()
			cfg.Resolver.OptimisticStart = false
			s := New(idx, fakeHealth{}, nil, cfg, Options{AnimeIDs: mapper,
				ProbedMedia: func(core.Release) (core.MediaInfo, bool) {
					return core.MediaInfo{Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Height: 1080, Width: 1920}}}, true
				},
				Discovered: func(context.Context, *core.Title) []core.Release { return []core.Release{fallback} },
			})
			defer s.Close()
			ctx := core.WithExplicitPlay(t.Context())
			req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7}}
			search := s.searchRequest(ctx, title)
			s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
			profile := SelectProfile(cfg.Quality, req.Client, req.User)
			prepared := &core.Resolution{Title: title.Key, Release: fallback, NZB: []byte("nzb:" + fallback.ID), HealthVerified: true, ProfileIdentity: profile.SelectionIdentity(), ResolvedAt: s.now()}
			switch path {
			case "saved", "feed":
				if path == "saved" {
					if err := s.RecordViewerChoice(ctx, 7, title, "", fallback, nil); err != nil {
						t.Fatal(err)
					}
				} else {
					ctx = t.Context()
				}
				got, err := s.Resolve(ctx, req)
				if err != nil || got.Release.ID != named.ID {
					t.Fatalf("expected live named release, got %v, %v", got, err)
				}
			case "ready-auto":
				if s.resolveReadyAuto(ctx, req, search, profile, prepared, nil, nil, &Trace{}) != nil {
					t.Error("ready-auto admitted partial result")
				}
			case "warm":
				s.rememberSearchResults(search, []core.Release{fallback})
				s.markVerifiedKeys(ctx, s.allVerificationKeys(fallback))
				if s.reuseVerifiedPlay(ctx, req, search, profile, prepared, recentWarmPick{}, nil, nil, &Trace{}) != nil {
					t.Error("warm pick admitted partial result")
				}
			}
		})
	}
}

type animeBatchIndexer struct {
	fakeIndexer
	first core.Release
}

func (idx *animeBatchIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	rows := []core.Release{idx.first}
	arrived(rows)
	select {
	case <-time.After(playStartDeadline + time.Second):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	arrived(idx.releases)
	return append(rows, idx.releases...), nil
}

func TestAnimeWaitForCompletedSearch(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		later bool
	}{{"mapped", true}, {"mapped", false}, {"unmapped", true}, {"ordinary", true}} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				title, mapper, _, fast, named := animeLastResortFixture(t)
				fast.Info.Height = 1080
				idx := &animeBatchIndexer{first: fast}
				want := fast.ID
				if tc.later {
					idx.releases = []core.Release{named}
					want = named.ID
				}
				opts := Options{}
				if tc.mode == "mapped" {
					opts.AnimeIDs = mapper
				} else {
					want = fast.ID
				}
				if tc.mode == "ordinary" {
					title.Keywords = nil
				}
				s := New(idx, fakeHealth{}, nil, testCfg(), opts)
				defer s.Close()
				ctx := core.WithExplicitPlay(t.Context())
				search := s.searchRequest(ctx, title)
				s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
				start := time.Now()
				got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
				if err != nil || got == nil {
					t.Fatal(err)
				}
				waited := time.Since(start) >= playStartDeadline+time.Second
				if got.Release.ID != want || waited != (tc.mode == "mapped") {
					t.Fatalf("later=%v: got %s after %v, want %s after source completion", tc.later, got.Release.ID, time.Since(start), want)
				}
			})
		})
	}
}

func TestAnimeUsenetFirstFallback(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	fallback.Info.Height = 1080
	named.Protocol, named.InfoHash, named.DebridCached = core.ProtocolTorrent, hashA, []string{"cached"}
	for _, tc := range []struct {
		name                  string
		only, torrent, rescue bool
		want                  string
	}{{"named torrent", false, true, false, named.ID}, {"ID-only rescue", false, true, true, named.ID}, {"singleton", false, false, false, fallback.ID}, {"Usenet only", true, true, false, fallback.ID}} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []core.Release{fallback}
			if tc.torrent {
				rows = append(rows, named)
			}
			cfg := testCfg()
			cfg.Resolver.SourcePreference, cfg.Resolver.SourceAlwaysFirst = PreferUsenet, tc.only
			idx := &rescueFakeIndexer{fakeIndexer: &fakeIndexer{releases: rows}}
			if tc.rescue {
				idx.releases, idx.rescued = []core.Release{named}, []core.Release{fallback}
			}
			s := New(idx, fakeHealth{}, nil, cfg, Options{AnimeIDs: mapper})
			defer s.Close()
			s.SetSourceSignals(cachedSet{hashA: true})
			ctx := core.WithExplicitPlay(t.Context())
			search := s.searchRequest(ctx, title)
			s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
			got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
			if err != nil {
				t.Fatal(err)
			}
			if got.Release.ID != tc.want {
				t.Errorf("picked %s, want %s", got.Release.ID, tc.want)
			}
		})
	}
}

func TestAnimeChannelPartialPool(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	title.Runtime = 24 * time.Minute
	fallback.Size, named.Size = 200<<20, 200<<20
	fallback.Info.Height = 1080
	for _, mode := range []string{"verified", "saved", "local", "remembered"} {
		t.Run(mode, func(t *testing.T) {
			r := fallback
			if mode == "local" {
				r.Protocol, r.GUID, r.NZBURL = "direct", "local-file:1", ""
			}
			s := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapper})
			defer s.Close()
			req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7}}
			req.Client.BroadcastBitrateKbps = 6000
			ctx := t.Context()
			search := s.searchRequest(ctx, title)
			s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
			s.markVerified(ctx, r.ID)
			if mode == "saved" {
				if err := s.RecordViewerChoice(ctx, 7, title, "", r, nil); err != nil {
					t.Fatal(err)
				}
			}
			var got core.Release
			var ok bool
			if mode == "remembered" {
				got, ok = s.ReadyRememberedChannelRelease(ctx, req, r)
			} else {
				s.rememberSearchResults(search, []core.Release{r, named})
				got, ok = s.ReadyChannelRelease(ctx, req)
			}
			if ok {
				t.Errorf("partial channel pool picked %s", got.ID)
			}
			s.markVerified(ctx, named.ID)
			if got, ok := s.ReadyRememberedChannelRelease(ctx, req, named); !ok || got.ID != named.ID {
				t.Fatal("verified named positive control failed")
			}
		})
	}
}

func TestAnimeRescueAfterNamedTiers(t *testing.T) {
	title, mapper, _, fallback, _ := animeLastResortFixture(t)
	fallback.Info.Height = 1080
	hd := withParsed(rel("dead-hd", "Mapped Alias S01E01 1080p WEB-DL", 1800))
	slot := versionSlot{Kind: "tier", Height: 1080}.id()
	for _, tc := range []struct{ name, lower, prefer, want string }{
		{"downgrade", "480p", "", "lower"}, {"step down", "720p", slot, "lower"},
		{"only dead named", "", "", fallback.ID}, {"auto slot dead named", "", core.KindAutoVersionID, fallback.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []core.Release{hd}
			if tc.lower != "" {
				rows = append(rows, withParsed(rel("lower", "Mapped Alias S01E01 "+tc.lower+" WEB-DL", 700)))
			}
			idx := &rescueFakeIndexer{fakeIndexer: &fakeIndexer{releases: rows}, rescued: []core.Release{fallback}}
			cfg := testCfg()
			cfg.Resolver.AlternativesPerResolution = true
			cfg.Resolver.OptimisticStart = false
			s := New(idx, fakeHealth{unhealthy: map[string]bool{hd.ID: true}}, nil, cfg, Options{AnimeIDs: mapper})
			defer s.Close()
			ctx := core.WithExplicitPlay(t.Context())
			search := s.searchRequest(ctx, title)
			s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
			got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps(), Prefer: tc.prefer})
			if err != nil || got == nil || got.Release.ID != tc.want {
				t.Fatalf("resolve failed or selected the wrong source: %v; want %s", err, tc.want)
			}
		})
	}
}

func TestAnimePartialRankAndIncompleteSlot(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	fallback.Info.Height = 1080
	cfg := testCfg()
	cfg.Resolver.AlternativesPerResolution = true
	cfg.Resolver.OfferHigherVersions = true
	s := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{AnimeIDs: mapper})
	defer s.Close()
	ctx := core.WithCachedIndexerSearch(core.WithUnattendedSearch(t.Context()))
	search := s.searchRequest(ctx, title)
	s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
	req := core.ResolveRequest{Title: title, Client: webCaps()}
	profile := SelectProfile(cfg.Quality, req.Client, nil)
	for _, r := range []core.Release{fallback, named} {
		rows, _, err := s.rankCandidatesLocal(ctx, req, search, profile, []core.Release{r}, nil, "", false)
		if err != nil || (len(rows) > 0) != (r.ID == named.ID) {
			t.Errorf("partial rank %s returned %d rows, %v", r.ID, len(rows), err)
		}
	}
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].MaxHeight = 720
	}
	s.UpdateConfig(cfg)
	s.storeSearchCacheEntry(searchCacheEntry{req: search, results: []core.Release{fallback}, incomplete: true}, nil)
	req.PreferredOnly = true
	req.Prefer = versionSlot{Kind: "tier", Height: 1080}.id()
	got, err := s.Resolve(ctx, req)
	if traces := s.Traces(); len(traces) == 0 || !slices.ContainsFunc(traces[0].Discovery, func(d DiscoveryTrace) bool { return d.Path == "cache" && d.Count == 1 }) {
		t.Fatal("slot did not rank the incomplete one-row cache")
	}
	if err == nil || got != nil {
		t.Errorf("incomplete relaxed slot admitted the ID-only row: err=%v", err)
	}
}

type incompleteAnimeRescue struct{ *rescueFakeIndexer }

func (i incompleteAnimeRescue) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	core.NoteSearchIncomplete(ctx)
	return i.rescueFakeIndexer.SearchRescue(ctx, req)
}

func TestAnimeFallbackRequiresCompletedDiscovery(t *testing.T) {
	title, mapper, _, fallback, _ := animeLastResortFixture(t)
	for _, tc := range []struct {
		name string
		idx  core.Indexer
	}{
		{"primary", &coverageIndexer{fakeIndexer: fakeIndexer{releases: []core.Release{fallback}}, note: core.NoteSearchIncomplete}},
		{"rescue", incompleteAnimeRescue{&rescueFakeIndexer{fakeIndexer: &fakeIndexer{}, rescued: []core.Release{fallback}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(tc.idx, fakeHealth{}, nil, testCfg(), Options{AnimeIDs: mapper})
			defer s.Close()
			ctx := core.WithExplicitPlay(t.Context())
			search := s.searchRequest(ctx, title)
			s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
			if got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()}); err == nil || got != nil {
				t.Fatal("ID-only candidate played before discovery completed")
			}
		})
	}
}

func TestAnimeRetryWithSkippedFeedCannotAdmitIDOnly(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	s := New(&fakeIndexer{releases: []core.Release{fallback}}, fakeHealth{}, nil, testCfg(), Options{
		AnimeIDs:   mapper,
		Discovered: func(context.Context, *core.Title) []core.Release { return []core.Release{named} },
	})
	defer s.Close()
	ctx := core.WithExplicitPlay(t.Context())
	search := s.searchRequest(ctx, title)
	s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
	if got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps(), Exclude: []string{"previous"}}); err == nil && got.Release.ID == fallback.ID {
		t.Fatal("exclusion retry skipped a named feed release and selected ID-only")
	}
}

type animeIDRule struct{ dubHooks }

func (r *animeIDRule) NewResolve(context.Context, core.ClientCaps) RankingSession { return r }
func (*animeIDRule) Match(rel core.Release, _ core.ReleaseCondition, _ bool) (bool, bool) {
	return rel.ID == "allowed", true
}

func TestAnimeFinalSelectionKeepsPluginRules(t *testing.T) {
	title, mapper, _, fallback, _ := animeLastResortFixture(t)
	allowed := fallback
	allowed.ID, allowed.GUID = "allowed", "allowed"
	cfg := testCfg()
	for i := range cfg.Quality.Profiles {
		cfg.Quality.Profiles[i].ReleaseRules = []core.ReleaseRule{{ID: "access", Name: "Access", Action: "require", Conditions: []core.ReleaseCondition{{Field: "plugin:test/access", Operator: "equals", Value: "yes"}}}}
	}
	s := New(&fakeIndexer{releases: []core.Release{fallback, allowed}}, fakeHealth{}, nil, cfg, Options{AnimeIDs: mapper})
	defer s.Close()
	s.SetRankingHooks(&animeIDRule{})
	search := s.searchRequest(t.Context(), title)
	s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
	got, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()})
	if err != nil || got == nil || got.Release.ID != allowed.ID {
		t.Fatalf("plugin did not admit its one eligible ID-only release: %v", err)
	}
}

func TestAnimeNamesakeCorroboration(t *testing.T) {
	title, mapper, _, fallback, _ := animeLastResortFixture(t)
	named := withParsed(rel("named", "Mapped Alias S01E01 1080p", 1800))
	for _, pool := range [][]core.Release{{named}, {fallback, named}} {
		s := New(&fakeIndexer{releases: pool}, fakeHealth{}, nil, testCfg(), Options{
			AnimeIDs:       mapper,
			SeriesNamesake: func(context.Context, core.RatingKey, string, int) (bool, error) { return true, nil },
		})
		defer s.Close()
		ctx := core.WithExplicitPlay(t.Context())
		search := s.searchRequest(ctx, title)
		s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
		got, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
		if err != nil || got == nil || got.Release.ID != named.ID {
			t.Errorf("namesake pool of %d: want healthy named release, got %v (err %v)", len(pool), got, err)
		}
	}
}

func TestAnimeFinalDiscoveredFeed(t *testing.T) {
	title, mapper, _, fallback, named := animeLastResortFixture(t)
	title.ShowKey = core.ShowKey(456)
	for _, mode := range []string{"auto slot", "show choice", "forgotten"} {
		for _, tc := range []struct {
			name string
			feed []core.Release
		}{{"empty", nil}, {"named", []core.Release{named}}} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				var reads atomic.Int32
				s := New(&fakeIndexer{releases: []core.Release{fallback}}, fakeHealth{}, nil, testCfg(), Options{
					AnimeIDs: mapper, Vault: &putNoopVault{replayVault{entry: vault.Entry{Health: vault.HealthDead}}},
					Discovered: func(context.Context, *core.Title) []core.Release { reads.Add(1); return tc.feed },
				})
				defer s.Close()
				ctx := core.WithExplicitPlay(t.Context())
				req := core.ResolveRequest{Title: title, Client: webCaps(), User: &core.User{ID: 7}}
				switch mode {
				case "auto slot":
					req.Prefer = core.KindAutoVersionID
				case "show choice":
					other := *title
					other.Key, other.Episode = core.EpisodeKey(456, 1, 2), 2
					if err := s.RecordViewerChoice(ctx, req.User.ID, &other, "", named, nil); err != nil || s.viewerShowChoiceForResolve(req) == nil {
						t.Fatalf("show choice fixture: %v", err)
					}
				case "forgotten":
					if err := s.Forget(ctx, title); err != nil {
						t.Fatal(err)
					}
				}
				search := s.searchRequest(ctx, title)
				s.seaDexKeys[seaDexLookupKey(search)] = seaDexKeyCache{updatedAt: s.now()}
				got, err := s.Resolve(ctx, req)
				if reads.Load() == 0 {
					t.Error("skipped discovered feed")
				}
				if len(tc.feed) == 0 && (err != nil || got == nil || got.Release.ID != fallback.ID) {
					t.Errorf("singleton did not play: %v", err)
				}
				if len(tc.feed) > 0 && got != nil && got.Release.ID == fallback.ID {
					t.Error("played ID-only over named feed row")
				}
			})
		}
	}
}

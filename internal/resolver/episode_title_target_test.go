package resolver

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// A release with a translated episode title is accepted (as #1187 allows),
// and its target must carry the episode-title languages and the sibling
// titles so the open-time file check can reach the same verdict.
func TestEpisodeTargetCarriesTitleLanguagesAndSiblings(t *testing.T) {
	ctx := context.Background()
	title := &core.Title{
		Key: core.EpisodeKey(404, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(404),
		ShowTitle: "The Terminal List", ShowYear: 2022, Title: "The Engram",
		Season: 1, Episode: 1, Language: "en",
	}
	svc := New(nil, nil, nil, config.Defaults(t.TempDir()), Options{
		EpisodeIdentity: func(_ context.Context, _ core.RatingKey, _ core.EpisodeOrder, _, _ int, _ []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{
				Episodes: map[int]string{2: "Encoding", 3: "Consolidation"},
				StoredTitles: map[core.RatingKey][]string{
					core.EpisodeKey(404, 1, 1): {"The Engram"},
					core.EpisodeKey(404, 1, 2): {"Encoding", "Codifica"},
				},
			}, nil
		},
	})
	defer svc.Close()
	const name = "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv"
	rel := core.Release{ID: "dub-s01e01", Name: name, Protocol: core.ProtocolTorrent, Size: 1 << 30, Info: releaseparse.Parse(name)}
	accepted, reason, err := svc.FeedCandidate(ctx, title, rel)
	if err != nil || reason != "" || accepted.Target == nil {
		t.Fatalf("release not accepted: reason=%q err=%v target=%+v", reason, err, accepted.Target)
	}
	raw, err := json.Marshal(accepted.Target)
	if err != nil {
		t.Fatal(err)
	}
	var fields struct {
		TitleLanguages     []string `json:"titleLanguages"`
		OtherEpisodeTitles []string `json:"otherEpisodeTitles"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(fields.TitleLanguages, []string{"en"}) {
		t.Fatalf("titleLanguages = %v, want [en]", fields.TitleLanguages)
	}
	for _, want := range []string{"Encoding", "Consolidation", "Codifica"} {
		if !slices.Contains(fields.OtherEpisodeTitles, want) {
			t.Fatalf("otherEpisodeTitles = %v, want %q", fields.OtherEpisodeTitles, want)
		}
	}
}

func titleListService(t *testing.T) *Service {
	t.Helper()
	svc := New(nil, nil, nil, config.Defaults(t.TempDir()), Options{
		EpisodeIdentity: func(_ context.Context, _ core.RatingKey, _ core.EpisodeOrder, _, _ int, _ []string) (core.EpisodeIdentity, error) {
			return core.EpisodeIdentity{
				Episodes: map[int]string{2: "Encoding", 3: "Consolidation"},
				StoredTitles: map[core.RatingKey][]string{
					core.EpisodeKey(404, 1, 1): {"The Engram"},
					core.EpisodeKey(404, 1, 2): {"Encoding", "Codifica"},
				},
			}, nil
		},
	})
	t.Cleanup(func() { svc.Close() })
	return svc
}

func titleListTitle() *core.Title {
	return &core.Title{
		Key: core.EpisodeKey(404, 1, 1), Type: core.TypeEpisode, ShowKey: core.ShowKey(404),
		ShowTitle: "The Terminal List", ShowYear: 2022, Title: "The Engram",
		Season: 1, Episode: 1, Language: "en",
		Released: time.Date(2022, 2, 1, 0, 0, 0, 0, time.UTC),
	}
}

// The lists help only a release that is dubbed into another language; a
// release in the catalogue's language keeps an empty target.
func TestEpisodeTargetCarriesTitleListsOnlyForDubbedReleases(t *testing.T) {
	svc := titleListService(t)
	title := titleListTitle()
	for _, tc := range []struct {
		name string
		rel  string
		want bool
	}{
		{"catalogue language", "The.Terminal.List.S01E01.The.Engram.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", false},
		{"dubbed", "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", true},
	} {
		rel := core.Release{ID: tc.name, Name: tc.rel, Protocol: core.ProtocolTorrent, Size: 1 << 30, Info: releaseparse.Parse(tc.rel),
			PubDate: title.Released.Add(time.Hour)}
		accepted, reason, err := svc.FeedCandidate(context.Background(), title, rel)
		if err != nil || reason != "" || accepted.Target == nil {
			t.Fatalf("%s: release not accepted: reason=%q err=%v target=%+v", tc.name, reason, err, accepted.Target)
		}
		got := len(accepted.Target.TitleLanguages) > 0 || len(accepted.Target.OtherEpisodeTitles) > 0
		if got != tc.want {
			t.Errorf("%s: target carries title lists=%v (languages=%v, siblings=%v), want %v",
				tc.name, got, accepted.Target.TitleLanguages, accepted.Target.OtherEpisodeTitles, tc.want)
		}
	}
}

// A dubbed season pack still carries the lists for open-time file checks.
func TestDubbedSeasonPackTargetCarriesTitleLists(t *testing.T) {
	svc := titleListService(t)
	title := titleListTitle()
	const name = "The.Terminal.List.S01.iTALiAN.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP"
	rel := core.Release{ID: "dub-pack", Name: name, Protocol: core.ProtocolTorrent, Size: 1 << 30, Info: releaseparse.Parse(name),
		PubDate: title.Released.Add(time.Hour)}
	accepted, reason, err := svc.FeedCandidate(context.Background(), title, rel)
	if err != nil || reason != "" || accepted.Target == nil {
		t.Fatalf("pack not accepted: reason=%q err=%v target=%+v", reason, err, accepted.Target)
	}
	if accepted.Target.PackID == "" {
		t.Fatalf("target is not a pack target: %+v", accepted.Target)
	}
	if !slices.Equal(accepted.Target.TitleLanguages, []string{"en"}) {
		t.Errorf("titleLanguages = %v, want [en]", accepted.Target.TitleLanguages)
	}
	for _, want := range []string{"Encoding", "Consolidation", "Codifica"} {
		if !slices.Contains(accepted.Target.OtherEpisodeTitles, want) {
			t.Errorf("otherEpisodeTitles = %v, want %q", accepted.Target.OtherEpisodeTitles, want)
		}
	}
}

func titleListRelease(id, name string, title *core.Title) core.Release {
	return core.Release{ID: id, Name: name, Protocol: core.ProtocolTorrent, Size: 1 << 30,
		Info: releaseparse.Parse(name), PubDate: title.Released.Add(time.Hour)}
}

func rankTitleListReleases(t *testing.T, svc *Service, title *core.Title, releases []core.Release) []candidate {
	t.Helper()
	var trace Trace
	cands, _, err := svc.rankCandidates(context.Background(), core.ResolveRequest{Title: title, Client: webCaps()},
		searchRequestFor(title), SelectProfile(svc.qualityCfg(), webCaps(), nil), releases, &trace, "")
	if err != nil {
		t.Fatal(err)
	}
	return cands
}

// The sibling title list is catalogue work: a ranking whose releases are all
// in the catalogue's language must not build it at all.
func TestEpisodeRankingWithoutDubbedReleaseNeverBuildsOtherEpisodeTitles(t *testing.T) {
	svc := titleListService(t)
	built := 0
	svc.otherEpisodeTitlesBuilt = func() { built++ }
	title := titleListTitle()
	releases := []core.Release{
		titleListRelease("plain", "The.Terminal.List.S01E01.The.Engram.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", title),
		titleListRelease("no-subtitle", "The.Terminal.List.S01E01.1080p.WEB-DL.H.264-NTb.mkv", title),
		titleListRelease("english-tag", "The.Terminal.List.S01E01.The.Engram.ENG.1080p.WEB-DL.H.264-GRP.mkv", title),
	}
	rankTitleListReleases(t, svc, title, releases)
	if built != 0 {
		t.Fatalf("other episode titles built %d times for a ranking with no dubbed release, want 0", built)
	}
}

// Several dubbed releases in one ranking build the sibling list once, and
// each of their targets carries it; a release in the catalogue's language
// still has none.
func TestEpisodeRankingBuildsOtherEpisodeTitlesOnceForDubbedReleases(t *testing.T) {
	svc := titleListService(t)
	built := 0
	svc.otherEpisodeTitlesBuilt = func() { built++ }
	title := titleListTitle()
	releases := []core.Release{
		titleListRelease("dub-1", "The.Terminal.List.S01E01.L.engramma.iTALiAN.MULTi.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", title),
		titleListRelease("dub-2", "The.Terminal.List.S01E01.L.engramma.iTALiAN.1080p.WEB-DL.H.264-NTb.mkv", title),
		titleListRelease("dub-3", "The.Terminal.List.S01E01.L.Engramma.ITA.ENG.1080p.AMZN.WEBRip.AAC.x265-Pir8.mkv", title),
		titleListRelease("plain", "The.Terminal.List.S01E01.The.Engram.1080p.AMZN.WEB-DL.DDP5.1.H.264-MeM.GP.mkv", title),
	}
	cands := rankTitleListReleases(t, svc, title, releases)
	if built != 1 {
		t.Fatalf("other episode titles built %d times for a ranking with several dubbed releases, want 1", built)
	}
	seen := map[string]bool{}
	for _, c := range cands {
		seen[c.rel.ID] = true
		if c.rel.Target == nil {
			t.Fatalf("candidate %s has no target", c.rel.ID)
		}
		dubbed := c.rel.ID != "plain"
		if got := len(c.rel.Target.TitleLanguages) > 0 || len(c.rel.Target.OtherEpisodeTitles) > 0; got != dubbed {
			t.Errorf("candidate %s: target carries title lists=%v (languages=%v, siblings=%v), want %v",
				c.rel.ID, got, c.rel.Target.TitleLanguages, c.rel.Target.OtherEpisodeTitles, dubbed)
		}
	}
	if !seen["dub-1"] {
		t.Error("no dubbed release survived the ranking; the test did not exercise the target lists")
	}
}

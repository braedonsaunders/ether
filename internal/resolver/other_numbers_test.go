package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// What the feed has tied to an episode by another way of counting plays at the first
// press, and never as another episode.
func TestACopyThatCountsTheSeasonsInAnotherWayPlays(t *testing.T) {
	const named = "Night.Harbor.S21E11.1080p.WEB.H264-NEST"
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	numbers := func(context.Context, core.RatingKey) (releasepolicy.EpisodeNumbers, error) {
		var n releasepolicy.EpisodeNumbers
		for episode := range 12 {
			start := time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 7*episode)
			n.Episodes = append(n.Episodes, releasepolicy.NumberedEpisode{Key: core.EpisodeKey(4242, 18, episode+1), Season: 18, Episode: episode + 1, Day: releasepolicy.EpisodeDay{Start: start, End: start.Add(24 * time.Hour)}})
		}
		return n, nil
	}
	title := func(episode int) *core.Title {
		return &core.Title{Key: core.EpisodeKey(4242, 18, episode), Type: core.TypeEpisode, Title: "Folge", ShowTitle: "Night Harbor", ShowKey: core.ShowKey(4242),
			ShowIDs: core.IDs{TMDB: 4242}, ShowYear: 2010, Season: 18, Episode: episode, Language: "en", Released: time.Date(2026, 10, 4, 0, 0, 0, 0, time.UTC).AddDate(0, 0, 7*(episode-1))}
	}
	copied := splitRelease(named)
	copied.PubDate = time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	for episode, plays := range map[int]bool{11: true, 10: false} {
		svc := New(&splitIndexer{}, fakeHealth{}, nil, testCfg(), Options{Now: func() time.Time { return now }, EpisodeNumbers: numbers,
			Discovered: func(context.Context, *core.Title) []core.Release { return []core.Release{copied} }})
		res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: title(episode), Client: webCaps()})
		if got := err == nil && res.Release.Name == named; got != plays {
			t.Errorf("episode %d plays %s: %v, want %v (%v)", episode, named, got, plays, err)
		}
		if plays && err == nil {
			target := res.Release.Target
			if target == nil || target.Season != 21 || target.Episode != 11 || target.CanonicalSeason != 18 || target.CanonicalEpisode != 11 {
				t.Errorf("target: %+v", target)
			}
			if !svc.RememberedReleaseAllowed(context.Background(), title(11), res.Release) || svc.RememberedReleaseAllowed(context.Background(), title(12), res.Release) {
				t.Error("it doesn't stay with its episode when somebody resumes")
			}
		}
		_ = svc.Close()
	}
}

func TestAStoredSplitPlaysAtTheFirstPress(t *testing.T) {
	svc := New(&splitIndexer{season: []string{again1}}, fakeHealth{}, nil, testCfg(), Options{
		StoredSeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, bool) { return []core.SeasonSplit{testSplit}, true },
		SeasonSplits: func(context.Context, int64) ([]core.SeasonSplit, error) {
			t.Error("asked for what is stored")
			return nil, nil
		},
	})
	defer svc.Close()
	title := &core.Title{Key: core.EpisodeKey(4242, 1, 13), Type: core.TypeEpisode, Title: "Folge", ShowTitle: "Night Harbor", ShowKey: core.ShowKey(4242),
		ShowIDs: core.IDs{TMDB: 4242}, ShowYear: 2024, Season: 1, Episode: 13, Language: "ja"}
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: title, Client: webCaps()})
	if err != nil || res.Release.Name != again1 {
		t.Fatalf("the first press: %+v, %v", res, err)
	}
}

// Nobody can say whether an episode without any date is out. Whoever presses Play gets
// the copy that is there.
func TestAnEpisodeWithoutAnyDatePlaysItsUnnamedCopy(t *testing.T) {
	const unnamed = "Night Harbor S01E02 1080p WEB h264"
	svc := New(&splitIndexer{episode: []string{unnamed}}, fakeHealth{}, nil, testCfg(), Options{})
	defer svc.Close()
	title := &core.Title{Key: core.EpisodeKey(4242, 1, 2), Type: core.TypeEpisode, Title: "Folge", ShowTitle: "Night Harbor", ShowKey: core.ShowKey(4242),
		ShowIDs: core.IDs{TMDB: 4242}, ShowYear: 2024, Season: 1, Episode: 2, Language: "en"}
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: title, Client: webCaps()})
	if err != nil || res.Release.Name != unnamed {
		t.Fatalf("plays %+v, %v", res, err)
	}
}

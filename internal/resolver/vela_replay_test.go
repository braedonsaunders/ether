package resolver

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// After a change of the quality Vela chooses among the copies of the play before.
// One that was too slow then is not among them, even when it is the only one.
func TestVelaReplayLeavesOutTheSlowCopy(t *testing.T) {
	ctx := t.Context()
	rel := func(id string, height int) core.Release {
		return core.Release{ID: id, Indexer: "idx", Protocol: core.ProtocolUsenet, Size: int64(height) << 21, Name: "Severance.S01E02." + id,
			Info: core.ReleaseInfo{Title: "Severance", Seasons: []int{1}, Episodes: []int{2}, Height: height, Source: core.SourceWEBDL, VideoCodec: "h264", AudioCodec: "aac"}}
	}
	big, small := rel("big", 1080), rel("small", 720)
	svc := New(&episodeChoiceIndexer{byEpisode: map[int][]core.Release{2: {big, small}}}, fakeHealth{}, openTestDB(t), testCfg(), Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: testEpisodeTitle(95396, 1, 2), User: &core.User{ID: 7}, Client: core.ClientCaps{Protocol: "vela", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}}
	profile := decideProfile(svc.qualityCfg(), req.Client, req.User, titleTarget(req.Title, svc.membershipFor(ctx, req.Title))).profile
	rank := func(pool ...core.Release) (ids []string) {
		t.Helper()
		ranked, err := svc.RankVelaReplay(ctx, req, profile, pool)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range ranked {
			ids = append(ids, r.ID)
		}
		return ids
	}
	if got := rank(big, small); len(got) != 2 || !slices.Contains(got, "big") {
		t.Fatalf("before: %v", got)
	}
	svc.ObserveSlowPlaybackSource(req.Title.Key, big)
	if got := rank(big, small); !slices.Equal(got, []string{"small"}) {
		t.Errorf("with another copy: %v", got)
	}
	if got := rank(big); len(got) != 0 {
		t.Errorf("the slow copy alone is chosen again: %v", got)
	}
	svc.ObserveRecoveredPlaybackSource(req.Title.Key, big)
	if got := rank(big); !slices.Equal(got, []string{"big"}) {
		t.Errorf("after it was fast again: %v", got)
	}
}

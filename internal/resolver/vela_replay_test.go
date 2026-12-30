package resolver

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestReplayRanksByQualityAfterSlowPlayback(t *testing.T) {
	ctx := t.Context()
	title := testEpisodeTitle(95396, 1, 2)
	rel := func(id string, height int) core.Release {
		return core.Release{ID: id, Indexer: "idx", Protocol: core.ProtocolUsenet, Size: int64(height) << 21, Name: title.ShowTitle + ".S01E02." + id,
			Info: core.ReleaseInfo{Title: title.ShowTitle, Seasons: []int{1}, Episodes: []int{2}, Height: height, Source: core.SourceWEBDL, VideoCodec: "h264", AudioCodec: "aac"}}
	}
	big, small := rel("big", 1080), rel("small", 720)
	db := openTestDB(t)
	cfg := testCfg()
	cfg.Usenet.Providers = nil
	svc := New(&episodeChoiceIndexer{byEpisode: map[int][]core.Release{2: {big, small}}}, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()
	req := core.ResolveRequest{Title: title, User: &core.User{ID: 7}, Client: core.ClientCaps{Protocol: "vela", MaxHeight: 1080, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}}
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
	want := []string{big.ID, small.ID}
	if got := rank(small, big); !slices.Equal(got, want) {
		t.Fatalf("first play ranked %v, want %v", got, want)
	}
	// An earlier server stored the slow result under the configured pool.
	path := fmt.Sprintf("usenet:%x", sha256.Sum256(nil))
	if _, err := db.ExecContext(ctx, "INSERT INTO resolver_slow_playback(rating_key,release_id,source_path,expires_at) VALUES(?,?,?,?)",
		int64(title.Key), big.ID, path, svc.now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	for _, viewer := range []int64{7, 8} {
		req.User = &core.User{ID: viewer}
		if got := rank(small, big); !slices.Equal(got, want) {
			t.Errorf("viewer %d ranked %v, want %v", viewer, got, want)
		}
		if got := rank(big); !slices.Equal(got, []string{big.ID}) {
			t.Errorf("viewer %d lost the only copy: %v", viewer, got)
		}
	}
}

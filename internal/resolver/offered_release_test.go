package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestOfferedReleaseReadsOnlyOnPlayMiss(t *testing.T) {
	db := store.OpenTest(t)
	s := New(&fakeIndexer{}, fakeHealth{}, db, testCfg(), Options{})
	defer s.Close()
	title := matrixTitle()
	r := variantReleases()[2]
	_, data, _ := storedReleaseSetDescriptor(r)
	if _, err := db.ExecContext(t.Context(), "INSERT INTO resolver_release_set(rating_key,member,batch,seq,release_json) VALUES(?,?,1,1,?)", title.Key, r.ID, string(data)); err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, key core.RatingKey, want bool, n int64) {
		t.Helper()
		ctx, stats := store.WithQueryStats(ctx)
		got, found := s.LookupOfferedRelease(ctx, key, r.ID)
		if found != want || found && got.GUID != r.GUID || stats.Queries() != n {
			t.Fatalf("found=%v queries=%d, want %v and %d", found, stats.Queries(), want, n)
		}
	}
	play := core.WithExplicitPlay(t.Context())
	check(t.Context(), title.Key, false, 0)
	check(core.WithColdDetail(t.Context(), title.Key), title.Key, false, 0)
	check(core.WithPlaybackProbe(play), title.Key, false, 0)
	check(play, title.Key, true, 1)
	check(play, core.MovieKey(604), false, 1)
	s.rememberReleases(title, []core.Release{r})
	check(play, title.Key, true, 0)
}

func TestOfferedReleaseStillChecksAdmission(t *testing.T) {
	for _, what := range []string{"allowed", "quality", "year", "blocked", "account"} {
		t.Run(what, func(t *testing.T) {
			ctx := core.WithExplicitPlay(t.Context())
			req := core.ResolveRequest{Title: matrixTitle(), User: &core.User{ID: 1}, Client: appleTVCaps(), PreferredOnly: true}
			r := variantReleases()[1]
			r.Protocol = core.ProtocolUsenet
			if what == "quality" {
				req.Client = webCaps()
				req.Client.QualityRuleMaxHeight = 1080
			}
			if what == "year" {
				r.Name = "The.Signal.2017.2160p.WEB-DL.DV.HDR.H.265-GRP"
			}
			req.Prefer = r.ID
			idx := &fakeIndexer{}
			var index core.Indexer = idx
			if what == "account" {
				d := debrid.NewIndexer(idx, nil)
				d.SetUsenetReady(func() bool { return false })
				index = d
			}
			s := New(index, fakeHealth{}, nil, testCfg(), Options{})
			defer s.Close()
			rows := s.normalizeSearchResults(s.cachedSearchRequest(req.Title), []core.Release{r})
			s.unionReleaseSet(req.Title.Key, rows)
			if what == "blocked" {
				if err := s.MarkBad(ctx, r.ID, "bad copy"); err != nil {
					t.Fatal(err)
				}
			}
			recovered, ok := s.LookupOfferedRelease(ctx, req.Title.Key, r.ID)
			if !ok {
				t.Fatal("missing descriptor")
			}
			allowed := what == "allowed"
			if err := s.CheckReleaseChoice(ctx, req, recovered, core.MediaInfo{}); (err == nil) != allowed {
				t.Errorf("Plex choice: %v", err)
			}
			res, err := s.Resolve(core.WithExactReleaseChoice(ctx, recovered), req)
			if (err == nil) != allowed || allowed && (res == nil || res.Release.ID != r.ID) || idx.searches.Load() != 0 {
				t.Errorf("broker choice: opened=%t err=%v searches=%d", res != nil, err, idx.searches.Load())
			}
		})
	}
}

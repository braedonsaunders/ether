package app

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// pageFeed is an indexer's feed with one page.
type pageFeed struct{ page []core.Release }

func (*pageFeed) FeedSources() []core.ReleaseFeed {
	return []core.ReleaseFeed{{ID: "idx", Name: "Fake", Generation: "one", Protocol: core.ProtocolTorrent, Supported: true, SinglePage: true}}
}

func (f *pageFeed) Recent(context.Context, string, int, int) ([]core.Release, error) {
	return slices.Clone(f.page), nil
}

// A page that a feed brought answers for a season, through the real
// availability, catalogue and resolver. The index and the metadata provider fail
// the test if anything is asked of them.
func TestFeedPageAnswersForASeason(t *testing.T) {
	index := &packIndex{}
	a, keys := heldShow(t, 3, index)
	ctx := t.Context()
	cfg := config.Defaults(t.TempDir())
	cfg.Availability.Monitor, cfg.Availability.Verify = true, false
	row := func(id, name string) core.Release {
		return core.Release{ID: id, IndexerID: "idx", Indexer: "Fake", Name: name, InfoHash: fmt.Sprintf("%040x", len(name)*1000+len(id)), Protocol: core.ProtocolTorrent, Size: 3 << 30, PubDate: time.Now()}
	}
	single, pack := row("a", "Boundary.Bay.S01E02.1080p.WEB-DL.H264-GRP"), row("bb", "Boundary.Bay.S01.1080p.WEB-DL.H264-GROUP")
	pack.Size, pack.Private = 9<<30, true
	feed := &pageFeed{page: []core.Release{single, pack, row("ccc", "Another.Show.S01E02.1080p.WEB-DL.H264-GRP"), row("dddd", "Boundary.Bay.S02E01.1080p.WEB-DL.H264-GRP")}}
	av, err := availability.New(availability.Deps{DB: a.db, Config: func() config.Config { return cfg }, Feeds: feed, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(av.Close)
	a.availability = av
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	monitor := func(on bool) {
		if err := a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor = on; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if monitor(false); a.keptFeeds() != nil {
		t.Error("feeds that nobody watches")
	}
	monitor(true)
	feeds := a.keptFeeds()
	var asks []core.KeepSeasonEpisode
	for _, key := range keys {
		title, err := a.catalog.CachedTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		asks = append(asks, core.KeepSeasonEpisode{Title: title, Profile: "1080p"})
	}
	ask := func() []core.KeepSeasonReview {
		t.Helper()
		got, err := feeds.FedReleases(ctx, asks, time.Now(), func() bool { return false })
		if err != nil || len(got) != len(asks) {
			t.Fatalf("%d answers: %v", len(got), err)
		}
		return got
	}
	for i, r := range ask() {
		if r.Err != nil || len(r.Eligible) != 0 {
			t.Errorf("before the feed is read episode %d has %+v", i+1, r)
		}
	}
	if err := av.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	// To a server that has not seen the page the pack is private too, however it asks.
	t.Cleanup(core.ForgetPrivateHashes)
	a.debrid = &debrid.Service{}
	for name, ask := range map[string]func() (bool, error){
		"what is stored":  func() (bool, error) { return a.storedPrivate(ctx, pack.InfoHash, "other") },
		"a leader's term": func() (bool, error) { err := a.noteStoredPrivate(ctx); return core.PrivateHashSeen(pack.InfoHash), err },
	} {
		core.ForgetPrivateHashes()
		if private, err := ask(); err != nil || !private || core.PrivateHashSeen(single.InfoHash) {
			t.Errorf("by %s the pack is private: %v, %v", name, private, err)
		}
	}
	for i, r := range ask() {
		want := 1 // the pack
		if i == 1 {
			want = 2
		}
		if r.Err != nil || len(r.Eligible) != want || !r.Ranked {
			t.Fatalf("episode %d has %+v", i+1, r)
		}
		for _, rel := range r.Eligible {
			if rel.Private != (rel.Name == pack.Name) || rel.PubDate.IsZero() || rel.IndexerID != "idx" {
				t.Errorf("episode %d: %+v", i+1, rel)
			}
			if rel.Name == pack.Name && (rel.Target == nil || rel.Target.Episode != i+1) {
				t.Errorf("the pack's target for episode %d is %+v", i+1, rel.Target)
			}
		}
	}
	news, err := feeds.Since(ctx, core.FeedMark{First: time.Now().Add(-time.Hour)}, 10)
	if err != nil || len(news) != 4 {
		t.Errorf("%d new rows, %v", len(news), err)
	}
	if len(index.searches) != 0 {
		t.Errorf("searched for %v", index.searches)
	}
}

// Keep's leader is told that feeds brought rows, and nobody in a household without
// Keep.
func TestFeedsBroughtTellsTheLeader(t *testing.T) {
	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "a", Name: "a"}}, nil)
	told := make(chan struct{}, 9)
	defer solo.Subscribe(runner.FeedTopic, func([]byte) { told <- struct{}{} })()
	a := &App{cluster: solo, log: quietLog()}
	a.feedsBrought(t.Context())
	a.keepRunner.Store = &keep.Store{}
	a.feedsBrought(t.Context())
	select {
	case <-told:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody was told")
	}
	if len(told) != 0 {
		t.Error("told without Keep, too")
	}
}

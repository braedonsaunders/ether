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
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// pageFeed is an indexer's feed with one page.
type pageFeed struct {
	page []core.Release
	gone bool
}

func (f *pageFeed) FeedSources() []core.ReleaseFeed {
	if f.gone {
		return nil
	}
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
	if cfg.Availability.Monitor = false; a.keptFeeds() != nil {
		t.Error("feeds that nobody watches")
	}
	cfg.Availability.Monitor = true
	if feed.gone = true; a.keptFeeds() != nil {
		t.Error("feeds of no source")
	}
	feed.gone = false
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

// A film from the feed's row to the add, through the real availability, catalogue,
// resolver, runner and matcher: it was searched for once, in vain, and waits.
func TestFeedPageGetsAFilm(t *testing.T) {
	index := &packIndex{}
	a, _ := heldShow(t, 1, index)
	ctx, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	film := core.MovieKey(77)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,imdb,title,sort_title,year,released_ts,runtime_sec,browsable,detail) VALUES(?,'movie',77,'tt0000077','Glass Harbour','Glass Harbour',2011,?,6600,1,1)`,
		int64(film), time.Date(2011, 5, 1, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
		t.Fatal(err)
	}
	var err error
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := a.cfg.Update(func(c *config.Config) error { c.Availability.Monitor = true; return nil }); err != nil {
		t.Fatal(err)
	}
	a.log, a.cluster = quietLog(), cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	row := func(id, name string) core.Release {
		return core.Release{ID: id, IndexerID: "idx", Indexer: "Fake", Name: name, InfoHash: fmt.Sprintf("%040x", len(name)*1000+len(id)), Protocol: core.ProtocolTorrent, Size: 6 << 30, PubDate: time.Now()}
	}
	// Named by the year of its festival, so the ID that the source gives decides.
	want := row("a", "Glass.Harbour.2009.1080p.WEB-DL.H264-GRP")
	want.Private, want.TitleIDs = true, core.IDs{IMDB: "tt0000077"}
	feed := &pageFeed{page: []core.Release{row("bb", "Glass.Harbour.2011.HDCAM.x264-GRP"), want, row("ccc", "Glass.Harbour.1987.1080p.WEB-DL.H264-GRP"), row("dddd", "Another.Harbour.2011.1080p.WEB-DL.H264-GRP")}}
	if a.availability, err = availability.New(availability.Deps{DB: a.db, Config: func() config.Config { c := a.cfg.Read(); c.Availability.Verify = false; return c }, Feeds: feed, Catalog: a.catalog, Validator: a.resolver, Logger: quietLog(),
		FeedsBrought: a.feedsBrought}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.availability.Close)

	s := keep.NewStore(a.db, nil)
	k, err := s.Add(ctx, keep.Keep{TitleKey: film, Profile: "1080p"}, keep.Reason{Reason: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}); err != nil {
		t.Fatal(err)
	}
	var sent []core.Release
	a.keepRunner = runner.Runner{Store: s, Cluster: a.cluster, Enabled: func() bool { return true }, AddsOn: func() bool { return true },
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			return &keep.Seasons{Store: leader, AddsOn: func() bool { return true }, Takers: func() []string { return []string{"cred"} }, Feeds: a.keptFeeds}
		}},
		NewPass: func(leader *keep.Store) runner.Step {
			return match.Sources{Title: a.catalog.CachedTitle, Search: a.resolver.SearchForKeep, Offered: a.resolver.OfferedForKeep, Home: a.homeRules, Vault: a.vault, InstallID: "local",
				Inventories: func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return nil, debrid.ErrFilesIncomplete
					}}}
				},
				Claim: func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
					return debrid.KeepClaim{}, false, nil
				},
				RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
				Add: func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download}); err != nil {
						return debrid.KeepReceipt{}, err
					}
					sent = append(sent, q.Release)
					return debrid.KeepReceipt{Outcome: debrid.KeepPending, Sent: true, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
				},
			}.LeaderPass(leader)
		}}
	ended := make(chan struct{})
	go func() { defer close(ended); a.keepRunner.Run(ctx) }()
	defer func() { stop(); <-ended }()
	comesTo := func(outcome keep.JobOutcome) {
		t.Helper()
		for ; ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
			if jobs, err := s.Jobs(ctx, k.ID); err == nil && len(jobs) == 1 && jobs[0].Status == keep.JobParked && jobs[0].Outcome == outcome {
				return
			}
		}
		jobs, _ := s.Jobs(t.Context(), k.ID)
		t.Fatalf("it does not come to %q: %+v", outcome, jobs)
	}
	comesTo(keep.JobNoRelease)
	if err := a.availability.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	comesTo(keep.JobDownloading)
	stop()
	<-ended
	if len(sent) != 1 || sent[0].ID != want.ID || sent[0].InfoHash != want.InfoHash || !sent[0].Private || len(index.searches) != 1 {
		t.Errorf("sent %+v after %d searches", sent, len(index.searches))
	}
}

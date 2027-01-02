package resolver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Nothing Ether remembers, guesses or hurries may change which accepted copy
// Auto plays. Every case below names a better and a worse copy that the
// profile and the device both take, and wants the better one.

type autoRuleSlate struct {
	name            string
	better, worse   string
	betterMB        int64
	worseMB         int64
	worseAtTop      bool // the worse copy reaches the profile's cutoff
	preferOriginal  bool
	profileLanguage string
}

var (
	autoRuleSameHeight = autoRuleSlate{name: "remux beside a 2160p webrip",
		better: "The.Signal.1999.2160p.UHD.BluRay.REMUX.TrueHD.HEVC-GOOD", betterMB: 60000,
		worse: "The.Signal.1999.2160p.WEBRip.AAC.HEVC-POOR", worseMB: 16000, worseAtTop: true}
	autoRuleLowerHeight = autoRuleSlate{name: "2160p beside a 1080p",
		better: "The.Signal.1999.2160p.WEB-DL.DDP5.1.HEVC-GOOD", betterMB: 16000,
		worse: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H264-POOR", worseMB: 5000}
)

const (
	autoRuleColdSearch = "no search yet"
	autoRuleWarmSearch = "search held"
	autoRuleOldSearch  = "search expired"
)

type autoRuleMemory struct {
	name string
	// saved marks a copy Ether holds: it may start without a search when it
	// reaches the cutoff.
	saved bool
	// remembered plays go through the recheck of the last play's copy.
	remembered bool
	cached     int // percent of the worse copy on disk
	playing    bool
	library    bool
}

var autoRuleMemories = []autoRuleMemory{
	{name: "nothing remembered"},
	{name: "a little of the worse copy cached", cached: 1},
	{name: "the worse copy cached whole", cached: 100},
	{name: "the worse copy playing elsewhere", cached: 100, playing: true, saved: true},
	{name: "the worse copy in the library", library: true, saved: true},
	{name: "the worse copy remembered from the last play", cached: 2, remembered: true, saved: true},
}

type autoRuleHealth struct{ slow *time.Duration }

func (h autoRuleHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	if strings.Contains(string(nzb), "better") && *h.slow > 0 {
		select {
		case <-time.After(*h.slow):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return true, nil
}

// autoRuleIndexer streams its rows like the real indexer set, after wait.
type autoRuleIndexer struct {
	fakeIndexer
	wait time.Duration
	err  error
}

func (i *autoRuleIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	select {
	case <-time.After(i.wait):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if i.err != nil {
		return nil, i.err
	}
	if arrived != nil {
		arrived(i.releases)
	}
	return i.releases, nil
}

type autoRuleWorld struct {
	t       *testing.T
	s       *Service
	indexer *autoRuleIndexer
	title   *core.Title
	better  core.Release
	worse   core.Release
	worseID string // the worse copy as Auto names it (the library's own id there)
	cached  int
	slow    time.Duration
	user    *core.User
	caps    core.ClientCaps
}

func newAutoRuleWorld(t *testing.T, slate autoRuleSlate, memory autoRuleMemory) *autoRuleWorld {
	t.Helper()
	w := &autoRuleWorld{t: t, title: matrixTitle(), cached: memory.cached,
		better: withParsed(rel("better", slate.better, slate.betterMB)),
		worse:  withParsed(rel("worse", slate.worse, slate.worseMB)),
		user:   &core.User{ID: 1, PreferOriginal: slate.preferOriginal},
		caps:   appleTVCaps(),
	}
	w.title.Language = "en"
	w.title.HomeVideoReleased = time.Date(1999, 12, 1, 0, 0, 0, 0, time.UTC)
	w.worseID = w.worse.ID
	height := 1080
	if slate.worseAtTop {
		height = 2160
	}
	media := core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
		{Type: "video", Codec: "hevc", Width: height * 16 / 9, Height: height},
		{Type: "audio", Codec: "eac3", Language: "en"}}}

	cfg := testCfg()
	for i := range cfg.Quality.Profiles {
		if cfg.Quality.Profiles[i].Name == "4K" {
			cfg.Quality.Profiles[i].Language = slate.profileLanguage
		}
	}
	opts := Options{}
	listed := []core.Release{w.worse, w.better}
	if memory.library {
		entry := vault.Entry{Key: "bt:ade449279c83427964987c34c28ee1256adf2e3c", Kind: vault.KindTorrent,
			Name: slate.worse, Size: slate.worseMB << 20, Health: vault.HealthOK}
		w.worseID = vault.ReleaseFor(entry).ID
		opts.Vault = &replayVault{entries: []vault.Entry{entry}}
		listed = []core.Release{w.better}
	}
	if memory.library || memory.playing || memory.remembered {
		opts.ProbedMedia = func(r core.Release) (core.MediaInfo, bool) {
			if r.ID != w.worseID {
				return core.MediaInfo{}, false
			}
			return media, true
		}
	}
	w.indexer = &autoRuleIndexer{fakeIndexer: fakeIndexer{releases: listed}}
	w.s = New(w.indexer, autoRuleHealth{&w.slow}, nil, cfg, opts)
	t.Cleanup(func() { w.s.Close() })
	w.s.SetLocalCacheStates(func(context.Context, []string) map[string]core.ReleaseCacheState {
		if w.cached == 0 {
			return nil
		}
		return map[string]core.ReleaseCacheState{w.worseID: {
			Bytes: w.worse.Size * int64(w.cached) / 100, Size: w.worse.Size, LastPlayed: w.s.now()}}
	})
	if memory.playing {
		w.s.SetCachedCopyPlayback(func(core.RatingKey) []core.PlayingCopy {
			return []core.PlayingCopy{{LastPlayed: w.s.now(), Media: media,
				Resolution: core.Resolution{Title: w.title.Key, Release: w.worse, NZB: []byte("nzb:worse")}}}
		}, nil, nil, nil)
	}
	return w
}

func (w *autoRuleWorld) ctx() context.Context {
	return core.WithExplicitPlay(core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback))
}

func (w *autoRuleWorld) search(state string) {
	w.t.Helper()
	if state == autoRuleColdSearch {
		return
	}
	req := w.s.searchRequest(w.ctx(), w.title)
	if _, _, err := w.s.searchWithNumbering(w.ctx(), &req, true); err != nil {
		w.t.Fatal(err)
	}
	if state == autoRuleOldSearch {
		time.Sleep(31 * time.Minute)
	}
}

// play is one Play from the start: "better" or "worse".
func (w *autoRuleWorld) play(remembered bool) string {
	w.t.Helper()
	req := core.ResolveRequest{Title: w.title, Client: w.caps, User: w.user}
	var res *core.Resolution
	var err error
	if remembered {
		res, err = w.s.RecheckPreparedAuto(w.ctx(), req, &core.Resolution{Title: w.title.Key,
			Release: w.worse, NZB: []byte("nzb:worse"), ResolvedAt: w.s.now().Add(-time.Hour)})
	} else {
		res, err = w.s.Resolve(w.ctx(), req)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	switch res.Release.ID {
	case w.better.ID:
		return "better"
	case w.worseID:
		return "worse"
	}
	return res.Release.ID
}

func TestAutoRememberedCopiesNeverOutrankBetterOnes(t *testing.T) {
	for _, slate := range []autoRuleSlate{autoRuleSameHeight, autoRuleLowerHeight} {
		for _, memory := range autoRuleMemories {
			for _, search := range []string{autoRuleColdSearch, autoRuleWarmSearch, autoRuleOldSearch} {
				t.Run(slate.name+"/"+memory.name+"/"+search, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						w := newAutoRuleWorld(t, slate, memory)
						w.search(search)
						got := w.play(memory.remembered)
						// A held copy at the cutoff may start without a search. With the
						// search expired only the library's own copy is still known alone.
						atCutoff := slate.worseAtTop && memory.saved &&
							(search == autoRuleColdSearch || search == autoRuleOldSearch && memory.library)
						if got != "better" && !(atCutoff && got == "worse") {
							t.Errorf("Auto played the %s copy", got)
						}
						time.Sleep(time.Minute)
						synctest.Wait()
					})
				})
			}
		}
	}
}

// One slow moment may start the worse copy. The next Play, with the better
// one answering, plays the better one.
func TestAutoSlowOnceRightNextTime(t *testing.T) {
	for _, slate := range []autoRuleSlate{autoRuleSameHeight, autoRuleLowerHeight} {
		for _, after := range []time.Duration{4 * time.Second, 10 * time.Second} {
			t.Run(slate.name+"/"+after.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newAutoRuleWorld(t, slate, autoRuleMemories[0])
					w.slow = after
					first := w.play(false)
					w.slow, w.cached = 0, 1
					for _, wait := range []time.Duration{10 * time.Minute, 48 * time.Hour} {
						time.Sleep(wait)
						if got := w.play(false); got != "better" {
							t.Errorf("first Play took the %s copy; %s later Auto played the %s copy", first, wait, got)
						}
					}
					time.Sleep(time.Minute)
					synctest.Wait()
				})
			})
		}
	}
}

func TestAutoGuessesNeverOutrankBetterCopies(t *testing.T) {
	lower := func(name, better, worse string) autoRuleSlate {
		return autoRuleSlate{name: name, better: better, betterMB: 16000, worse: worse, worseMB: 5000}
	}
	const web = "The.Signal.1999.1080p.WEB-DL.H264-POOR"
	multi := lower("MULTi name, viewer prefers original audio", "The.Signal.1999.2160p.WEB-DL.MULTi.DDP5.1.HEVC-GOOD", web)
	multi.preferOriginal = true
	dual := lower("DUAL name, viewer prefers original audio", "The.Signal.1999.2160p.WEB-DL.DUAL.DDP5.1.HEVC-GOOD", web)
	dual.preferOriginal = true
	english := lower("MULTi name, profile prefers English", "The.Signal.1999.2160p.WEB-DL.MULTi.DDP5.1.HEVC-GOOD", web)
	english.profileLanguage = "english"
	hdr := lower("HDR 2160p Blu-ray beside a 1080p remux", "The.Signal.1999.2160p.BluRay.DV.HDR.DTS-HD.x265-GOOD",
		"The.Signal.1999.1080p.BluRay.REMUX.AVC.DTS-HD-POOR")
	hdr.betterMB, hdr.worseMB = 30000, 30000
	for _, slate := range []autoRuleSlate{multi, dual, english, hdr} {
		t.Run(slate.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newAutoRuleWorld(t, slate, autoRuleMemories[0])
				if got := w.play(false); got != "better" {
					t.Errorf("Auto played the %s copy", got)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
			})
		})
	}
}

// A held copy below the cutoff asks the indexers first. When they fail or do
// not answer within Play's startup budget, it plays.
func TestAutoHeldCopyPlaysWhenNoIndexerAnswers(t *testing.T) {
	for _, memory := range autoRuleMemories {
		if !memory.saved {
			continue
		}
		for name, tc := range map[string]struct {
			wait  time.Duration
			err   error
			after time.Duration
		}{
			"search fails":      {wait: 300 * time.Millisecond, err: errors.New("down"), after: 300 * time.Millisecond},
			"nobody answers":    {wait: time.Minute, after: core.PlayStartBudget},
			"answers after 3 s": {wait: 3 * time.Second, after: 3 * time.Second},
		} {
			t.Run(memory.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					w := newAutoRuleWorld(t, autoRuleLowerHeight, memory)
					w.indexer.wait, w.indexer.err = tc.wait, tc.err
					want := "worse"
					if tc.err == nil && tc.wait < core.PlayStartBudget {
						want = "better"
					}
					pressed := time.Now()
					if got, took := w.play(memory.remembered), time.Since(pressed); got != want || took != tc.after {
						t.Errorf("Auto played the %s copy after %s, want the %s copy after %s", got, took, want, tc.after)
					}
					time.Sleep(2 * time.Minute)
					synctest.Wait()
				})
			})
		}
	}
}

// The bitrate guess for a player that struggles with large files chooses
// between copies of one height. It never costs height.
func TestAutoBitrateGuessNeverCostsHeight(t *testing.T) {
	remux := autoRuleLowerHeight
	remux.name = "large 2160p remux beside a 1080p"
	remux.better, remux.betterMB = "The.Signal.1999.2160p.UHD.BluRay.REMUX.TrueHD.HEVC-GOOD", 60000
	// Within one height the copy the guess admits is the better choice.
	fitting := autoRuleSameHeight
	fitting.name = "2160p within the guess beside a larger 2160p"
	fitting.better, fitting.worse = autoRuleSameHeight.worse, autoRuleSameHeight.better
	fitting.betterMB, fitting.worseMB = 16000, 60000
	for _, slate := range []autoRuleSlate{remux, fitting} {
		t.Run(slate.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newAutoRuleWorld(t, slate, autoRuleMemories[0])
				w.caps.SameHeightBitrateKbps = 40_000
				if got := w.play(false); got != "better" {
					t.Errorf("Auto played the %s copy", got)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
			})
		})
	}
}

// autoRows is the copy the version menu names for Auto: read from the engine,
// and from the held snapshot that detail pages serve.
func autoRows(t *testing.T, s *Service, req core.ResolveRequest) map[string]core.Release {
	t.Helper()
	named := map[string]core.Release{}
	variants, err := s.Variants(context.Background(), req, core.MaxVariants)
	if err != nil || len(variants) == 0 {
		t.Fatalf("Variants = %d rows, %v", len(variants), err)
	}
	named["version menu"] = variants[0].Release
	local := core.WithLocalResponse(context.Background())
	for range 2 {
		slots, err := s.VersionSlots(local, req, core.MaxVariants, true)
		if err != nil || len(slots) == 0 {
			t.Fatalf("VersionSlots = %d rows, %v", len(slots), err)
		}
		named["held menu"] = slots[0].Release
		synctest.Wait() // the first read starts the snapshot
	}
	return named
}

// A half-watched episode goes on with its own file. A choice made for this
// title replaces that file; a preference learned from another episode of the
// series does not.
func TestAutoRowOfAHalfWatchedEpisodeNamesItsFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		episode := episodeTitle()
		episode.ShowKey = core.ShowKey(1396)
		other := *episode
		other.Key, other.Episode = core.EpisodeKey(1396, 1, 2), 2
		idx := &fakeIndexer{releases: []core.Release{
			rel("uhd3", "Boundary.Bay.S01E03.2160p.WEB-DL.DDP5.1.HEVC-GOOD", 6000),
			rel("hd3", "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H264-POOR", 2500),
			rel("hd2", "Boundary.Bay.S01E02.1080p.WEB-DL.DDP5.1.H264-POOR", 2500),
		}}
		svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
		defer svc.Close()
		ctx := core.WithExplicitPlay(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback))
		req := core.ResolveRequest{Title: episode, Client: appleTVCaps(), User: &core.User{ID: 7}}
		first, err := svc.Resolve(ctx, req)
		if err != nil || first.Release.Info.Height != 2160 {
			t.Fatalf("first play = %+v, %v", first, err)
		}
		picked, err := svc.Resolve(ctx, core.ResolveRequest{Title: &other, Client: req.Client, User: req.User})
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.RecordViewerChoice(t.Context(), 7, &other, picked.Release.ID, picked.Release, nil); err != nil {
			t.Fatal(err)
		}
		// The preference does steer an episode that is not half watched.
		for surface, rel := range autoRows(t, svc, req) {
			if rel.Info.Height != 1080 {
				t.Fatalf("before any play the %s names %s", surface, rel.Name)
			}
		}
		req.PlayedRelease, req.PlayedSelector = first.Release.ID, core.KindAutoVersionID
		req.PlayedReleaseRecord, req.ResumePlayback = &first.Release, true
		for surface, rel := range autoRows(t, svc, req) {
			if rel.ID != first.Release.ID {
				t.Errorf("the %s names %s for Auto", surface, rel.Name)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}

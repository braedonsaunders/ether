package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/vault"
)

// providerHealth is a check that waits for a provider. Every beat it gets an answer;
// without one it hangs until it is cancelled.
type providerHealth struct {
	beat, takes time.Duration
	hidden      string // this copy's files have to be identified first
	checks      atomic.Int32
	ended       atomic.Value
}

func (h *providerHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	h.checks.Add(1)
	if h.hidden != "" && string(nzb) == "nzb:"+h.hidden {
		ctx, cancel := core.ObfuscatedHealthContext(ctx)
		if cancel == nil {
			return false, errors.New("no time to identify the files")
		}
		defer cancel()
		<-ctx.Done()
		h.ended.Store(ctx.Err())
		return false, fmt.Errorf("%w: %w", core.ErrSourceLayoutUnknown, ctx.Err())
	}
	started := time.Now()
	for h.beat == 0 || time.Since(started) < h.takes {
		var beat <-chan time.Time
		if h.beat > 0 {
			beat = time.After(h.beat)
		}
		select {
		case <-ctx.Done():
			h.ended.Store(ctx.Err())
			return false, ctx.Err()
		case <-beat:
			core.NoteProviderAnswer(ctx)
		}
	}
	return true, nil
}

func (h *providerHealth) VerifyArticles(ctx context.Context, _, _ []string) (bool, error) {
	return h.Check(ctx, nil)
}

// A check in a Play that gets no answer for two seconds is given up: it is cancelled, which
// does not count against the provider, no other copy is checked first, and the copy is
// opened. One that is only slow to finish is waited for.
func TestPlayGivesUpACheckThatGetsNoAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		h      *providerHealth
		silent bool
		took   time.Duration
	}{
		{"no answer", &providerHealth{}, true, silentCheckTime},
		{"slow answers", &providerHealth{beat: 1500 * time.Millisecond, takes: 3 * time.Second}, false, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(&fakeIndexer{releases: continuationReleases(1)}, tc.h, nil, testCfg(), Options{HealthTTL: -1})
				defer s.Close()
				ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
				pressed := time.Now()
				res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
				took := time.Since(pressed)
				if err != nil || res.Release.ID != "source00" || took < tc.took || took > tc.took+500*time.Millisecond {
					t.Fatalf("Play = %s, %v after %s; want source00 after %s", played(res), err, took, tc.took)
				}
				if res.UnverifiedPlaybackFallback != tc.silent || res.SilentFor > 0 != tc.silent {
					t.Errorf("opened unchecked %t, silent for %s; want silent %t", res.UnverifiedPlaybackFallback, res.SilentFor, tc.silent)
				}
				if ended, _ := tc.h.ended.Load().(error); tc.silent && (!errors.Is(ended, context.Canceled) || errors.Is(ended, context.DeadlineExceeded)) {
					t.Errorf("the check ended with %v, want it cancelled", ended)
				}
				if n := tc.h.checks.Load(); n != 1 {
					t.Errorf("%d checks, want 1", n)
				}
			})
		})
	}
}

// The files of most large copies have to be identified first, which has a longer limit of
// its own. Without an answer that is given up as well. What such a copy holds is not known,
// so the next one is opened.
func TestPlayGivesUpIdentifyingFilesWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{hidden: "source00"}
		s := New(&fakeIndexer{releases: continuationReleases(2)}, h, nil, testCfg(), Options{HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "source01" || took > silentCheckTime+2*time.Second {
			t.Fatalf("Play = %s, %v after %s; want source01 within %s", played(res), err, took, silentCheckTime+2*time.Second)
		}
		if ended, _ := h.ended.Load().(error); !errors.Is(ended, context.Canceled) {
			t.Errorf("identifying ended with %v, want it cancelled", ended)
		}
	})
}

// A picked copy of Ether's own list has a check of its own. Without an answer it is given
// up the same way: the copy is opened, not searched for or checked a second time, and it
// is not marked as dead.
func TestAPickedKeptCopyIsOpenedWhenItsCheckGetsNoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{}
		v := &replayVault{entry: vault.Entry{Key: "sample", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20, Health: vault.HealthOK}}
		idx := &fakeIndexer{releases: continuationReleases(1)}
		s := New(idx, h, nil, testCfg(), Options{Vault: v, Verifier: h, HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "vault-sample"})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "vault-sample" || res.SilentFor == 0 || took > silentCheckTime+500*time.Millisecond {
			t.Fatalf("Play = %s, %v after %s; want the picked copy, opened after %s", played(res), err, took, silentCheckTime)
		}
		if n := h.checks.Load(); n != 1 || idx.searches.Load() != 0 || v.entry.Health != vault.HealthOK {
			t.Errorf("%d checks, %d searches, health %v; want one check and nothing marked", n, idx.searches.Load(), v.entry.Health)
		}
	})
}

// A picked copy that was only saved a moment ago, beside another version, has no result of
// a check yet. It opens as fast as one that is not saved, and is checked once it plays.
func TestAPickedCopySavedWithoutAResultOpensAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &providerHealth{beat: 900 * time.Millisecond, takes: 20 * time.Second}
		v := &replayVault{entry: vault.Entry{Key: "sample", Kind: vault.KindUsenet, Name: "The.Signal.1999.1080p.WEB-DL.H264-GRP", Size: 8000 << 20}}
		idx := &fakeIndexer{releases: continuationReleases(1)}
		s := New(idx, h, nil, testCfg(), Options{Vault: v, Verifier: h, HealthTTL: -1})
		defer s.Close()
		ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
		pressed := time.Now()
		res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "vault-sample", PreferredOnly: true})
		took := time.Since(pressed)
		if err != nil || res.Release.ID != "vault-sample" || !res.DeferredPlaybackHealth || took > 500*time.Millisecond {
			t.Fatalf("Play = %s, %v after %s; want the picked copy at once", played(res), err, took)
		}
		if n := h.checks.Load(); n != 0 || idx.searches.Load() != 0 || v.entry.Health != vault.HealthUnknown {
			t.Errorf("%d checks, %d searches, health %v; want none and nothing marked", n, idx.searches.Load(), v.entry.Health)
		}
	})
}

// The watch hands on what it sees, and the work nobody waits for has none.
func TestWatchOfACheckHandsOnWhatItReceives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var got int
		ctx := core.WithSourceProgress(t.Context(), &core.SourceProgress{Received: func(n int) { got += n }})
		ctx, _ = withUnverifiedPool(ctx)
		watched, silent, end := watchSilence(ctx, "x", func() {})
		defer end()
		for range 4 {
			time.Sleep(silentCheckTime - 200*time.Millisecond)
			core.SourceProgressFrom(watched).Received(10)
		}
		if watched.Err() != nil || silent() || got != 40 {
			t.Fatalf("ended %v, silent %t, handed on %d", watched.Err(), silent(), got)
		}
		time.Sleep(silentCheckTime + 200*time.Millisecond)
		if watched.Err() == nil || !silent() || t.Context().Err() != nil {
			t.Fatalf("still waits: %v, silent %t", watched.Err(), silent())
		}
	})
	rel := continuationReleases(1)[0]
	speculative, _ := core.WithSpeculative(t.Context())
	if ctx, _ := withUnverifiedPool(speculative); opensAnyway(ctx, rel) {
		t.Error("speculative work gives up a check early")
	}
}

// The check just before a copy opens is given up after the same silence. That says nothing
// about the copy: it is not marked, and the caller opens it.
func TestTheCheckBeforeOpeningGivesUpWithoutAVerdict(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    *providerHealth
		want error
		took time.Duration
	}{
		{"no answer", &providerHealth{}, core.ErrPlaybackSourceTimeout, silentCheckTime},
		{"slow answers", &providerHealth{beat: 1500 * time.Millisecond, takes: 6 * time.Second}, nil, 6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New(&fakeIndexer{}, tc.h, nil, testCfg(), Options{HealthTTL: -1})
				defer s.Close()
				res := &core.Resolution{Title: 1, Release: continuationReleases(1)[0], NZB: []byte("nzb:kept")}
				started := time.Now()
				err := s.VerifyPlaybackResolution(core.WithExplicitPlay(t.Context()), res)
				if took := time.Since(started); !errors.Is(err, tc.want) || took < tc.took || took > tc.took+500*time.Millisecond {
					t.Fatalf("check = %v after %s, want %v after %s", err, took, tc.want, tc.took)
				}
				if s.barred(t.Context(), res.Release, res.NZB) {
					t.Fatal("the copy is marked as broken")
				}
			})
		})
	}
}

// packHealth is a check of a pack for one episode. It gives err for the ones in lacks.
type packHealth struct {
	episode int
	lacks   []int
	err     error
	checks  int
}

func (h *packHealth) Check(context.Context, []byte) (bool, error) {
	h.checks++
	if slices.Contains(h.lacks, h.episode) {
		return false, h.err
	}
	return true, nil
}

type packIndexer struct{ *fakeIndexer }

func (packIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return []byte(scopedNZB), nil
}

// packRun plays episodes of one season pack.
type packRun struct {
	s *Service
	h *packHealth
	t *testing.T
}

func newPackRun(t *testing.T, err error, lacks ...int) *packRun {
	h := &packHealth{err: fmt.Errorf("%w: %w", core.ErrReleaseRejected, err), lacks: lacks}
	s := New(packIndexer{&fakeIndexer{}}, h, nil, testCfg(), Options{HealthTTL: -1})
	t.Cleanup(func() { _ = s.Close() })
	return &packRun{s, h, t}
}

func (r *packRun) release(episode int) core.Release {
	r.h.episode = episode
	rel := core.Release{ID: fmt.Sprintf("pack-e%d", episode), Name: "Show.S01.1080p", Protocol: core.ProtocolUsenet, NZBURL: "https://indexer.example/get/1",
		Info: core.ReleaseInfo{Title: "Show", Seasons: []int{1}, FullSeason: true}, Target: &core.ReleaseTarget{Season: 1, Episode: episode}}
	r.s.rememberReleases(&core.Title{Key: core.EpisodeKey(1, 1, episode), Type: core.TypeEpisode}, []core.Release{rel})
	return rel
}

// The ways a copy is looked at: just before it opens, and in the ranked search, which notes
// what it finds.
func (r *packRun) verify(episode int) error {
	rel := r.release(episode)
	return r.s.VerifyPlaybackResolution(core.WithExplicitPlay(r.t.Context()), &core.Resolution{Title: core.EpisodeKey(1, 1, episode), Release: rel, NZB: []byte(scopedNZB)})
}

func (r *packRun) rank(episode int) error {
	rel := r.release(episode)
	v := r.s.validateOne(core.WithExplicitPlay(r.t.Context()), rel)
	if v.err != nil {
		r.s.recordFailedValidation(r.t.Context(), rel, v)
	}
	return v.err
}

// What a pack holds does not change: an episode it lacks is looked for once. It says
// nothing about the others. Missing volumes do.
func TestAPackIsRejectedForTheEpisodeItLacks(t *testing.T) {
	open := func(r *packRun, episode int) error { // it opened unchecked and did not play
		return errors.Join(r.h.err, r.s.MarkUnreadable(r.t.Context(), r.release(episode), []byte(scopedNZB), "invalid source on open"))
	}
	for name, first := range map[string]func(*packRun, int) error{"before opening": (*packRun).verify, "ranked": (*packRun).rank, "opened": open} {
		for _, err := range []error{stream.ErrNoPlayableFile, core.ErrWrongContent, stream.ErrIncomplete} {
			whole := err == stream.ErrIncomplete
			if whole && name == "opened" {
				continue // nobody looked at the rest of the pack
			}
			t.Run(name+"/"+err.Error(), func(t *testing.T) {
				r := newPackRun(t, err, 5)
				now := time.Now()
				r.s.now = func() time.Time { return now }
				if first(r, 5) == nil {
					t.Fatal("episode 5 passed")
				}
				now = now.Add(failedHealthTTL + time.Minute)
				before := r.h.checks
				if r.verify(5) == nil || r.rank(5) == nil || r.h.checks != before {
					t.Fatalf("episode 5 was checked %d times more", r.h.checks-before)
				}
				if err := r.rank(6); (err != nil) != whole {
					t.Fatalf("episode 6 in the ranked search: %v", err)
				}
			})
		}
	}
}

// The owner's own passed check of the copy, or allowing it, lifts all of that.
func TestTheOwnerLiftsARejectedPack(t *testing.T) {
	lift := map[string]func(*packRun, string) error{
		"checked": func(r *packRun, id string) error {
			_, err := r.s.CheckRelease(r.t.Context(), id, core.EpisodeKey(1, 1, 5))
			return err
		},
		"allowed": func(r *packRun, id string) error {
			if _, err := r.s.Unblock(r.t.Context(), id); err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
			return nil
		},
	}
	for name, lift := range lift {
		for way, first := range map[string]func(*packRun, int) error{"before opening": (*packRun).verify, "ranked": (*packRun).rank} {
			for _, err := range []error{stream.ErrNoPlayableFile, stream.ErrIncomplete} {
				t.Run(name+"/"+way+"/"+err.Error(), func(t *testing.T) {
					r := newPackRun(t, err, 5)
					if first(r, 5) == nil {
						t.Fatal("episode 5 passed")
					}
					r.h.lacks = nil
					if err := lift(r, "pack-e5"); err != nil {
						t.Fatal(err)
					}
					if err := r.rank(5); err != nil {
						t.Fatalf("afterwards: %v", err)
					}
				})
			}
		}
	}
}

// A post of one episode has no others, also when it is numbered another way: what did not
// play is left out under the same address too. A file of a pack is known by its content
// after a restart.
func TestWhichPostsHoldMoreThanWhatWasAskedFor(t *testing.T) {
	one := core.Release{Protocol: core.ProtocolUsenet, Info: core.ReleaseInfo{Title: "Show", Seasons: []int{1}, Episodes: []int{5}},
		Target: &core.ReleaseTarget{Season: 1, Episode: 5, Aliases: []core.EpisodeNumber{{Season: 2, Episode: 1}}}}
	pack, file := one, one
	pack.Info = core.ReleaseInfo{Title: "Show", Seasons: []int{1}, FullSeason: true}
	file.Target = &core.ReleaseTarget{ExactFile: "Show/e05.mkv"}
	for _, tc := range []struct {
		name   string
		rel    core.Release
		keys   []string
		others bool
	}{
		{"one episode", one, []string{one.ScopedContentID("nzb:post")}, false},
		{"a season", pack, nil, true},
		{"a file", file, nil, true},
		{"a file after a restart", core.Release{}, []string{file.ScopedContentID("nzb:post")}, true},
		{"a film after a restart", core.Release{}, []string{"nzb:post"}, false},
	} {
		if got := holdsOthers(tc.rel, tc.keys...); got != tc.others {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

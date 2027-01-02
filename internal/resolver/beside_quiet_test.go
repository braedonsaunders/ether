package resolver

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// besideHealth is a news server on which each copy is whole after its time, and says
// nothing until then.
type besideHealth struct {
	mu      sync.Mutex
	whole   map[string]time.Duration
	steady  bool                     // the first copy answers question after question
	all     bool                     // and so do the others
	asks    map[string]time.Duration // a check that waits for a connection first
	checked []string
}

func (h *besideHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	id := string(nzb[len("nzb:"):])
	h.mu.Lock()
	h.checked = append(h.checked, id)
	h.mu.Unlock()
	if wait := h.asks[id]; wait > 0 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait):
			core.SourceProgressFrom(ctx).Asked()
		}
	}
	whole := time.After(h.whole[id])
	for {
		select {
		case <-whole:
			return true, nil
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(900 * time.Millisecond):
			if id == "source00" && h.steady || id != "source00" && h.all {
				core.NoteProviderAnswer(ctx)
			}
		}
	}
}

// Play asks the best copy first. When that says nothing the next ones are asked beside it,
// and after a short time the best whole one plays: nobody waits longer for a slow copy.
func TestPlayAsksTheNextCopiesBesideASilentOne(t *testing.T) {
	const ms = time.Millisecond
	const slow = 8 * time.Second
	for _, tc := range []struct {
		name    string
		large   [4]time.Duration // the copies with the larger picture
		small   time.Duration
		plays   string
		from    time.Duration
		until   time.Duration
		checked int // at most
	}{
		{"four silent copies", [4]time.Duration{slow, slow, slow, slow}, 300 * ms, "source04", 0, 2200 * ms, 5},
		{"the better one in 0.9 s", [4]time.Duration{900 * ms, slow, slow, slow}, 300 * ms, "source00", 900 * ms, 900 * ms, 5},
		{"the third in 0.5 s", [4]time.Duration{slow, slow, 500 * ms, slow}, 300 * ms, "source02", 0, 2200 * ms, 5},
		{"the better one answers a question every 0.9 s", [4]time.Duration{3600 * ms, slow, slow, slow}, 1200 * ms, "source00", 3600 * ms, 3600 * ms, 5},
		{"every copy answers a question every 0.9 s", [4]time.Duration{3600 * ms, 3600 * ms, 3600 * ms, 3600 * ms}, 3600 * ms, "source00", 3600 * ms, 3600 * ms, 1},
		{"all whole and quick", [4]time.Duration{200 * ms, 200 * ms, 200 * ms, 200 * ms}, 200 * ms, "source00", 200 * ms, 200 * ms, 1},
	} {
		for _, language := range []bool{false, true} {
			for _, searching := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s,language=%v,searching=%v", tc.name, language, searching), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						releases := continuationReleases(5)
						h := &besideHealth{whole: map[string]time.Duration{}, steady: tc.from > 3*time.Second}
						for i := range tc.large {
							releases[i].Size = releases[i].Size * int64(8-i) / 8 // an upload of its own
							h.whole[releases[i].ID] = tc.large[i]
						}
						releases[4].Name = "The.Signal.1999.720p.WEB-DL.H.264.AAC-GRP"
						releases[4].Size /= 3
						h.whole[releases[4].ID] = tc.small
						var sources core.Indexer = &fakeIndexer{releases: releases}
						if searching {
							sources = &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases}}
						}
						s := New(sources, h, nil, testCfg(), Options{HealthTTL: -1})
						defer s.Close()
						ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
						if language {
							ctx, _ = core.WithAudioSearch(ctx, nil)
						}
						pressed := time.Now()
						res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
						took := time.Since(pressed)
						h.mu.Lock()
						checked := slices.Clone(h.checked)
						h.mu.Unlock()
						t.Logf("%s after %s with checks %v", played(res), took, checked)
						if searching {
							tc.until += 700 * ms // the search ends first
						}
						if err != nil || res.Release.ID != tc.plays || res.UnverifiedPlaybackFallback || took < tc.from || took > tc.until {
							t.Fatalf("Play = %s, %v after %s; want %s, checked, after %s to %s", played(res), err, took, tc.plays, tc.from, tc.until)
						}
						if !language && tc.checked == 1 && took > time.Second {
							tc.checked = 3 // without a language two more are asked after a short time, as ever
						}
						if len(checked) > tc.checked {
							t.Fatalf("%d checks: %v; want at most %d", len(checked), checked, tc.checked)
						}
					})
				})
			}
		}
	}
}

// Checks that are answered but do not end have the time they always had: a Play waits no
// longer because more copies were asked. Then the best one that was answered opens.
func TestPlayWaitsNoLongerBecauseMoreCopiesAreAsked(t *testing.T) {
	for _, steady := range []bool{true, false} {
		for _, searching := range []bool{false, true} {
			t.Run(fmt.Sprintf("first answers=%v,searching=%v", steady, searching), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					releases := continuationReleases(7)
					h := &besideHealth{whole: map[string]time.Duration{}, steady: steady, all: true}
					for i := range releases {
						releases[i].Size = releases[i].Size * int64(8-i) / 8 // an upload of its own
						h.whole[releases[i].ID] = 20 * time.Second
					}
					var sources core.Indexer = &fakeIndexer{releases: releases}
					if searching {
						sources = &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases}}
					}
					s := New(sources, h, nil, testCfg(), Options{HealthTTL: -1})
					defer s.Close()
					ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
					pressed := time.Now()
					res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
					took := time.Since(pressed)
					want := "source00"
					if !steady {
						want = "source01"
					}
					h.mu.Lock()
					defer h.mu.Unlock()
					t.Logf("%s after %s with checks %v", played(res), took, h.checked)
					if err != nil || res.Release.ID != want || !res.UnverifiedPlaybackFallback || took > playStartDeadline+100*time.Millisecond {
						t.Fatalf("Play = %s, %v after %s; want %s, unchecked, within %s", played(res), err, took, want, playStartDeadline)
					}
				})
			})
		}
	}
}

// One silent copy uses up the short time, though the small one is whole only just after it.
// The next better ones do not get it again.
func TestPlayGivesTheShortTimeOnce(t *testing.T) {
	for _, late := range []time.Duration{0, 300 * time.Millisecond, time.Second} { // until the second copy is asked
		for _, all := range []bool{true, false} { // it answers a question every 0.9 s
			for _, searching := range []bool{false, true} {
				t.Run(fmt.Sprintf("late=%s,answers=%v,searching=%v", late, all, searching), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						releases := continuationReleases(3)
						releases[1].Size = releases[1].Size * 7 / 8 // an upload of its own
						releases[2].Name = "The.Signal.1999.720p.WEB-DL.H.264.AAC-GRP"
						releases[2].Size /= 3
						h := &besideHealth{all: all, asks: map[string]time.Duration{releases[1].ID: late}, whole: map[string]time.Duration{
							releases[0].ID: 8 * time.Second, releases[1].ID: 8 * time.Second, releases[2].ID: 1500 * time.Millisecond}}
						var sources core.Indexer = &fakeIndexer{releases: releases}
						limit := 2200 * time.Millisecond
						if searching {
							sources = &slowTailIndexer{fakeIndexer: fakeIndexer{releases: releases}}
							limit += 700 * time.Millisecond
						}
						s := New(sources, h, nil, testCfg(), Options{HealthTTL: -1})
						defer s.Close()
						ctx := core.WithIndexerPurpose(core.WithExplicitPlay(t.Context()), core.IndexerPurposePlayback)
						pressed := time.Now()
						res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
						if took := time.Since(pressed); err != nil || res.Release.ID != "source02" || took > limit {
							t.Fatalf("Play = %s, %v after %s; want source02 within %s", played(res), err, took, limit)
						}
					})
				})
			}
		}
	}
}

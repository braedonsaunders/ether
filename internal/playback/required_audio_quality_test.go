package playback

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// pageIndexer refuses a new download to unattended work, as a real indexer
// does: a title page may use what an earlier Play already holds.
type pageIndexer struct {
	mu       sync.Mutex
	releases []core.Release
	held     map[string]bool
}

func (*pageIndexer) Name() string { return "fake" }

func (i *pageIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return slices.Clone(i.releases), nil
}

func (i *pageIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.held[r.ID] && core.WarmingUsesKnownSources(ctx) && !core.PreparationDownload(ctx) {
		return nil, core.ErrForegroundOnly
	}
	i.held[r.ID] = true
	return []byte("nzb-" + r.ID), nil
}

func (i *pageIndexer) offer(releases ...core.Release) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.releases = releases
}

type playedCopyWorld struct {
	h     *harness
	res   *resolver.Service
	ix    *pageIndexer
	caps  core.ClientCaps
	small core.Release
}

func episodeCopy(id, name string, size int64) core.Release {
	return core.Release{ID: id, GUID: id, IndexerID: "ix", Indexer: "fake", Name: "Boundary.Bay.S01E01." + name,
		NZBURL: "x", Size: size, PubDate: time.Now().Add(-30 * 24 * time.Hour), Grabs: 100}
}

// newPlayedCopyWorld has a 4K profile that takes 1080p and up and requires
// English, and one 720p copy that was played: its tracks are known. The
// larger copies, whose names say no language, appear afterwards.
func newPlayedCopyWorld(t *testing.T, larger []string, audio string) (*playedCopyWorld, []core.Release) {
	t.Helper()
	w := &playedCopyWorld{small: episodeCopy("small", "720p.WEB-DL.DDP5.1.H.264-A", 2<<30)}
	small := mkv("small", 2<<30, 58*time.Minute)
	small.Height, small.AudioLanguages = 720, []string{"eng"}
	files := []*fakeRelease{small}
	releases := make([]core.Release, 0, len(larger))
	for _, id := range larger {
		releases = append(releases, episodeCopy(id, "2160p.WEB-DL.MULTi.DDP5.1.H.265-"+id, 8<<30))
		file := mkv(id, 8<<30, 58*time.Minute)
		file.Height, file.Codec, file.AudioLanguages = 2160, "hevc", []string{audio}
		files = append(files, file)
	}
	w.ix = &pageIndexer{releases: []core.Release{w.small}, held: map[string]bool{}}
	db := playbackFixtureDB(t, true)
	w.h = newHarness(t, files, nil, func(h *harness, _ *Options) {
		h.db = db
		h.cfg.Quality.Rules = nil
		profile := &h.cfg.Quality.Profiles[0]
		profile.MinHeight, profile.Language, profile.AudioLanguageMode = 1080, "en", core.AudioLanguageModeRequired
		w.res = resolver.New(w.ix, keptPlayHealth{}, db, h.cfg, resolver.Options{Now: h.clock.Now})
		h.testResolver = w.res
	})
	t.Cleanup(func() { _ = w.res.Close() })
	w.res.SetProbedMediaPage(w.h.m.CachedReleaseProbeIn, w.h.m.WithReleaseProbePage)
	w.h.m.deps.FetchNZB = w.ix.FetchNZB
	w.h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return w.h.cfg.Quality.Profiles[0] }
	w.h.catalog.titles[epKey].Language = "en"
	w.caps = defaultCaps("phone")
	w.caps.Protocol, w.caps.MaxHeight = "plex", 2160
	w.caps.VideoCodecs = []string{"h264", "hevc"}
	if got := w.play(t); got != "small" {
		t.Fatalf("the first Play took %s", got)
	}
	return w, releases
}

func (w *playedCopyWorld) play(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(core.WithExplicitPlay(t.Context()), 30*time.Second)
	defer cancel()
	ps, err := w.h.m.Prepare(ctx, owner, epKey, w.caps)
	if err != nil {
		t.Fatalf("Play: %v", err)
	}
	w.h.m.Stop(ps.ID)
	return ps.Resolution.Release.ID
}

// searchAgain is the console's "Search again": it forgets the title and lists
// its releases anew.
func (w *playedCopyWorld) searchAgain(t *testing.T) {
	t.Helper()
	w.h.clock.Advance(24 * time.Hour)
	if err := w.res.ForgetPlayback(t.Context(), w.h.catalog.titles[epKey]); err != nil {
		t.Fatal(err)
	}
	w.h.m.InvalidateTitle(epKey)
	if _, err := w.res.SearchReleases(t.Context(), w.h.catalog.titles[epKey], resolver.SearchOptions{}); err != nil {
		t.Fatal(err)
	}
}

// openPageAndPlay is a Plex client: the title's page, the queue, then Play.
func (w *playedCopyWorld) openPageAndPlay(t *testing.T) string {
	t.Helper()
	id := identity{userID: owner.ID, clientID: w.caps.ClientID, key: epKey, surface: w.h.m.playbackSurface(string(w.caps.Protocol))}
	if !w.h.m.Prewarm(t.Context(), owner, epKey, w.caps, core.PrewarmOptions{Reason: core.PrewarmDetail, PlayIntent: true}) {
		t.Fatal("warm-up not admitted")
	}
	settleWarm(t, w.h, id)
	ctx, cancel := context.WithTimeout(core.WithQueuePlayProbe(core.WithExplicitPlay(t.Context())), 30*time.Second)
	defer cancel()
	if err := w.h.m.ProbePlexPlayHeaders(ctx, owner, epKey, w.caps, "", true); err != nil {
		t.Fatalf("queue: %v", err)
	}
	return w.play(t)
}

// A copy below the profile's quality is not played again and again only
// because it was opened once, while allowed copies were never looked at.
func TestPlayedCopyBelowProfileYieldsToUnopenedAllowedOne(t *testing.T) {
	w, larger := newPlayedCopyWorld(t, []string{"large"}, "eng")
	w.ix.offer(append(larger, w.small)...)
	w.searchAgain(t)
	if got := w.openPageAndPlay(t); got != "large" {
		t.Fatalf("Play took %s", got)
	}
}

// Allowed copies that turn out to lack the language are opened no further than
// the walk's own limit, and the copy whose audio is known plays.
func TestAllowedCopiesWithoutTheLanguageEndAtTheKnownOne(t *testing.T) {
	var ids []string
	for n := range 7 {
		ids = append(ids, fmt.Sprintf("large%d", n))
	}
	w, larger := newPlayedCopyWorld(t, ids, "ger")
	w.ix.offer(append(larger, w.small)...)
	w.searchAgain(t)
	before := w.h.engine.openCount()
	got := w.openPageAndPlay(t)
	w.h.engine.mu.Lock()
	opens := slices.Clone(w.h.engine.opens[before:])
	w.h.engine.mu.Unlock()
	slices.Sort(opens)
	opened := slices.DeleteFunc(slices.Compact(opens), func(id string) bool { return !strings.HasPrefix(id, "large") })
	t.Logf("opened %d larger copies (%v), then %s", len(opened), opened, got)
	if got != "small" || len(opened) > resolver.MaxUnknownAudioProbes {
		t.Fatalf("Play took %s after opening %v", got, opened)
	}
	// The next Play knows them and opens none again.
	before = w.h.engine.openCount()
	got = w.play(t)
	w.h.engine.mu.Lock()
	t.Logf("next Play took %s, opening %v", got, w.h.engine.opens[before:])
	w.h.engine.mu.Unlock()
}

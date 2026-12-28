package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// namesakeCatalog overrides the harness catalogue's Namesakes answer and
// records how often playback asked.
type namesakeCatalog struct {
	*fakeCatalog
	namesakes map[core.RatingKey]bool
	asked     int
	updated   map[core.RatingKey]time.Duration
}

func (c *namesakeCatalog) Namesakes(_ context.Context, key core.RatingKey) (bool, error) {
	c.asked++
	return c.namesakes[key], nil
}

func (c *namesakeCatalog) UpdateRuntime(_ context.Context, key core.RatingKey, runtime time.Duration) error {
	if c.updated == nil {
		c.updated = map[core.RatingKey]time.Duration{}
	}
	c.updated[key] = runtime
	if t := c.titles[key]; t != nil {
		cp := *t
		cp.Runtime = runtime
		c.titles[key] = &cp
	}
	return nil
}

// withReleaseIDs stamps the reported identifiers the resolver would attach
// to a release, so the identifier gate sees an explicit conflict.
func (h *harness) withReleaseIDs(releaseID string, ids core.IDs) {
	for i := range h.resolver.candidates {
		if h.resolver.candidates[i].ID == releaseID {
			h.resolver.candidates[i].TitleIDs = ids
		}
	}
}

// TestNamesakeRuntimeRejectsWrongFilm is the lasting invariant: two namesake
// 2026 movies share a normalized title and year, a release is named for one
// but its probed duration belongs to the other, so it is rejected and the
// next candidate plays.
func TestNamesakeRuntimeRejectsWrongFilm(t *testing.T) {
	// "The Runner" (catalogue runtime 98m); the release holds an 85m file.
	catalogue := 98 * time.Minute
	probed := 85 * time.Minute
	h := newHarness(t, []*fakeRelease{mkv("wrong", 100_000, probed), mkv("right", 100_000, catalogue)}, []string{"wrong", "right"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: catalogue}
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	h.m.deps.Catalog = cat

	ps := h.prepare(owner, movieKey, "c1")
	if got := ps.Info.Duration; got != catalogue {
		t.Fatalf("played duration = %v, want %v (namesake with the wrong film played)", got, catalogue)
	}
	if h.resolver.isBad("wrong") {
		t.Fatal("title mismatch must not globally blacklist the release")
	}
	if h.resolver.isBad("right") {
		t.Fatal("correct release was blocked")
	}
}

// TestNamesakeNonAmbiguousKeepsExtendedCut proves the gate is namesake-only:
// an unambiguous title keeps a probed duration that differs from catalogue.
func TestNamesakeNonAmbiguousKeepsExtendedCut(t *testing.T) {
	catalogue := 98 * time.Minute
	probed := 130 * time.Minute // an extended cut
	h := newHarness(t, []*fakeRelease{mkv("extended", 100_000, probed)}, []string{"extended"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: catalogue}
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{}}
	h.m.deps.Catalog = cat

	ps := h.prepare(owner, movieKey, "c1")
	if got := ps.Info.Duration; got != probed {
		t.Fatalf("played duration = %v, want %v (extended cut should play)", got, probed)
	}
	if h.resolver.isBad("extended") {
		t.Fatal("extended cut of an unambiguous title was blocked")
	}
}

// TestNamesakeIdentifierConflictSkipsRelease rejects a release whose reported
// identifiers name the other title before it is opened.
func TestNamesakeIdentifierConflictSkipsRelease(t *testing.T) {
	// Both carry the catalogue runtime so the duration gate leaves them alone.
	h := newHarness(t, []*fakeRelease{mkv("other", 100_000, 98*time.Minute), mkv("this", 100_000, 98*time.Minute)}, []string{"other", "this"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: 98 * time.Minute, IDs: core.IDs{TMDB: 100}}
	h.withReleaseIDs("other", core.IDs{TMDB: 200})
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	h.m.deps.Catalog = cat

	ps := h.prepare(owner, movieKey, "c1")
	if h.m.lookup(ps.ID) == nil {
		t.Fatal("no session")
	}
	if h.tr.probes != 1 {
		// Only the surviving release was opened for probing.
		t.Fatalf("probes = %d, want 1 (the conflicting release should be skipped)", h.tr.probes)
	}
	if reason, ok := h.resolver.bad["other"]; !ok || reason != "release names the other title" {
		t.Fatalf("bad reason = %q, want identifier conflict", reason)
	}
}

// TestNamesakeLookupCachedOnce proves playback asks the catalogue once per
// title, not once per candidate.
func TestNamesakeLookupCachedOnce(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("wrong", 100_000, 85*time.Minute), mkv("right", 100_000, 98*time.Minute)}, []string{"wrong", "right"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: 98 * time.Minute}
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	h.m.deps.Catalog = cat

	h.prepare(owner, movieKey, "c1")
	if cat.asked != 1 {
		t.Fatalf("namesake lookups = %d, want 1 (cached per title)", cat.asked)
	}
}

// TestNamesakeDurationTolerance checks the tolerance bound in isolation.
func TestNamesakeDurationTolerance(t *testing.T) {
	cases := []struct {
		name     string
		runtime  time.Duration
		probed   time.Duration
		mismatch bool
	}{
		{"exact", 98 * time.Minute, 98 * time.Minute, false},
		{"within 8m slack short", 98 * time.Minute, 91 * time.Minute, false},
		{"beyond 8m slack short", 98 * time.Minute, 85 * time.Minute, true},
		{"within ratio long", 200 * time.Minute, 220 * time.Minute, false},
		{"beyond ratio long", 200 * time.Minute, 230 * time.Minute, true},
		{"unknown probe", 98 * time.Minute, 0, false},
		{"unknown runtime", 0, 85 * time.Minute, false},
	}
	for _, c := range cases {
		if got := namesakeDurationMismatch(c.runtime, c.probed); got != c.mismatch {
			t.Errorf("%s: mismatch = %v, want %v", c.name, got, c.mismatch)
		}
	}
}

type rejectCollector struct {
	core.Resolver
	rejected []string
}

func (r *rejectCollector) RejectRelease(_ context.Context, _ core.RatingKey, rel core.Release) error {
	r.rejected = append(r.rejected, rel.ID)
	return nil
}

// TestRuntimeConsensusOverridesStaleCatalogueMetadata verifies that when
// upstream catalogue metadata has the wrong runtime (e.g. "The Runner" 2026:
// 1h26m in catalogue vs 1h37m56s in every actual release), three independent
// releases agreeing on the probed duration establish consensus, play without
// permanently rejecting earlier candidates, and persist the corrected runtime.
func TestRuntimeConsensusOverridesStaleCatalogueMetadata(t *testing.T) {
	catalogue := 86 * time.Minute
	actual := 97*time.Minute + 56*time.Second
	h := newHarness(t, []*fakeRelease{
		mkv("r1", 100_000, actual),
		mkv("r2", 100_000, actual+2*time.Second),
		mkv("r3", 100_000, actual-1*time.Second),
	}, []string{"r1", "r2", "r3"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "The Runner", Year: 2026, Runtime: catalogue}
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	h.m.deps.Catalog = cat
	rec := &rejectCollector{Resolver: h.resolver}
	h.m.deps.Resolver = rec

	ps := h.prepare(owner, movieKey, "c1")
	if !durationsAgree(ps.Info.Duration, actual) {
		t.Fatalf("played duration = %v, want ~%v", ps.Info.Duration, actual)
	}
	if len(rec.rejected) != 0 {
		t.Fatalf("good releases were rejected despite consensus: %v", rec.rejected)
	}
	if got := cat.updated[movieKey]; !durationsAgree(got, actual) {
		t.Fatalf("stored runtime updated to %v, want ~%v", got, actual)
	}
}

// TestRuntimeConsensusTwoCandidateFallback verifies that when only two
// independent candidates exist and both agree on the true duration, exhausting
// candidates adopts the held fallback rather than failing playback.
func TestRuntimeConsensusTwoCandidateFallback(t *testing.T) {
	catalogue := 86 * time.Minute
	actual := 97*time.Minute + 56*time.Second
	h := newHarness(t, []*fakeRelease{
		mkv("r1", 100_000, actual),
		mkv("r2", 100_000, actual),
	}, []string{"r1", "r2"})
	h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "The Runner", Year: 2026, Runtime: catalogue}
	cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
	h.m.deps.Catalog = cat
	rec := &rejectCollector{Resolver: h.resolver}
	h.m.deps.Resolver = rec

	ps := h.prepare(owner, movieKey, "c1")
	if ps.Info.Duration != actual {
		t.Fatalf("played duration = %v, want %v", ps.Info.Duration, actual)
	}
	if len(rec.rejected) != 0 {
		t.Fatalf("unexpected rejections: %v", rec.rejected)
	}
	if got := cat.updated[movieKey]; got != actual {
		t.Fatalf("stored runtime = %v, want %v", got, actual)
	}
}

// TestRuntimeConsensusIgnoresRepostsAndTrailers ensures that reposts of one
// wrong file and short trailers/samples can never manufacture consensus.
func TestRuntimeConsensusIgnoresRepostsAndTrailers(t *testing.T) {
	t.Run("reposts of one wrong file cannot form consensus", func(t *testing.T) {
		catalogue := 98 * time.Minute
		wrong := 85 * time.Minute
		h := newHarness(t, []*fakeRelease{
			mkv("rep1", 100_000, wrong),
			mkv("rep2", 100_000, wrong),
			mkv("rep3", 100_000, wrong),
			mkv("right", 100_000, catalogue),
		}, []string{"rep1", "rep2", "rep3", "right"})
		for i := 0; i < 3; i++ {
			h.resolver.candidates[i].InfoHash = "deadbeef01"
		}
		h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "Runner", Year: 2026, Runtime: catalogue}
		cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
		h.m.deps.Catalog = cat
		rec := &rejectCollector{Resolver: h.resolver}
		h.m.deps.Resolver = rec

		ps := h.prepare(owner, movieKey, "c1")
		if ps.Info.Duration != catalogue {
			t.Fatalf("played duration = %v, want %v", ps.Info.Duration, catalogue)
		}
		if len(rec.rejected) != 3 {
			t.Fatalf("rejected = %v, want all 3 wrong reposts", rec.rejected)
		}
		if _, ok := cat.updated[movieKey]; ok {
			t.Fatalf("repost unexpectedly overwrote catalogue runtime: %v", cat.updated[movieKey])
		}
	})

	t.Run("trailers never form consensus", func(t *testing.T) {
		catalogue := 86 * time.Minute
		trailer := 2 * time.Minute
		h := newHarness(t, []*fakeRelease{
			mkv("t1", 100_000, trailer),
			mkv("t2", 100_000, trailer),
			mkv("t3", 100_000, trailer),
			mkv("real", 100_000, catalogue),
		}, []string{"t1", "t2", "t3", "real"})
		h.catalog.titles[movieKey] = &core.Title{Key: movieKey, Type: core.TypeMovie, Title: "The Runner", Year: 2026, Runtime: catalogue}
		cat := &namesakeCatalog{fakeCatalog: h.catalog, namesakes: map[core.RatingKey]bool{movieKey: true}}
		h.m.deps.Catalog = cat

		ps := h.prepare(owner, movieKey, "c1")
		if ps.Info.Duration != catalogue {
			t.Fatalf("played duration = %v, want %v", ps.Info.Duration, catalogue)
		}
		if _, ok := cat.updated[movieKey]; ok {
			t.Fatalf("trailers unexpectedly overwrote catalogue runtime: %v", cat.updated[movieKey])
		}
	})
}

func TestClosedRuntimeTrackerRejectsLateFallback(t *testing.T) {
	tracker := newRuntimeTracker(nil)
	tracker.close(nil)
	if tracker.tryStashFallback(&generation{}, &core.Resolution{}, time.Minute) {
		t.Fatal("closed tracker took ownership of late fallback")
	}
}

func TestShortEpisodeRuntimeConsensus(t *testing.T) {
	const expected = 84 * time.Minute
	const short = 42 * time.Minute
	title := &core.Title{Key: epKey, Type: core.TypeEpisode, Runtime: expected}
	a := core.Release{ID: "a", Name: "Boundary.Bay.S01E01.1080p-GROUPA"}
	b := core.Release{ID: "b", Name: "Boundary.Bay.S01E01.720p-GROUPB"}
	c := core.Release{ID: "c", Name: "Boundary.Bay.S01E01.1080p-GROUPC"}

	vote := func(rt *runtimeTracker, r core.Release, file string, d time.Duration) (runtimeDecision, time.Duration) {
		t.Helper()
		if !releaseRuntimeMismatch(title, r, file, d, false) {
			if episodeRuntimeCandidate(r, file) {
				rt.observeMatch()
			}
			return runtimeAcceptLive, 0
		}
		decision, runtime, _ := rt.observeMismatch(r, d, runtimeConsensusEligible(title, r, file, d), shortEpisodeRuntime(title, d))
		return decision, runtime
	}

	t.Run("three independent short cuts", func(t *testing.T) {
		rt := newRuntimeTracker(nil)
		for _, r := range []core.Release{a, b} {
			if got, _ := vote(rt, r, r.Name, short-time.Second); got != runtimeDefer {
				t.Fatalf("before quorum: decision = %v, want defer", got)
			}
		}
		if got, runtime := vote(rt, c, c.Name, short); got != runtimeAcceptLive || runtime != short-time.Second {
			t.Fatalf("third release: decision = %v, runtime = %v", got, runtime)
		}
	})

	t.Run("one short cut is rejected when the attempt ends", func(t *testing.T) {
		rt := newRuntimeTracker(nil)
		if got, _ := vote(rt, a, a.Name, short); got != runtimeDefer {
			t.Fatalf("decision = %v, want defer", got)
		}
		if _, _, _, _, ok := rt.takeFallback(); ok {
			t.Fatal("one release became playable")
		}
		rec := &rejectCollector{}
		m := &Manager{deps: Deps{Resolver: rec}}
		rt.commitPendingRejections(t.Context(), m, &session{title: title})
		if len(rec.rejected) != 1 || rec.rejected[0] != a.ID {
			t.Fatalf("rejections = %v, want only %q", rec.rejected, a.ID)
		}
	})

	t.Run("catalogue match wins over two short cuts", func(t *testing.T) {
		rt := newRuntimeTracker(nil)
		for _, r := range []core.Release{a, b} {
			if got, _ := vote(rt, r, r.Name, short); got != runtimeDefer {
				t.Fatalf("decision = %v, want defer", got)
			}
		}
		if got, runtime := vote(rt, c, c.Name, expected); got != runtimeAcceptLive || runtime != 0 {
			t.Fatalf("matching release: decision = %v, runtime override = %v", got, runtime)
		}
		if got, _ := vote(rt, core.Release{ID: "d", Name: "Boundary.Bay.S01E01.1080p-GROUPD"}, c.Name, short); got != runtimeDefer {
			t.Fatalf("a match failed to veto later consensus: %v", got)
		}
	})

	t.Run("combined files packs samples and reposts do not add votes", func(t *testing.T) {
		rt := newRuntimeTracker(nil)
		vote(rt, a, a.Name, short)
		vote(rt, b, b.Name, short)
		for _, filename := range []string{"Boundary.Bay.S01E01-E02.mkv", "Boundary.Bay.S01.mkv", "Sample/S01E01.mkv"} {
			if got, _ := vote(rt, c, filename, short); got != runtimeRejectImmediate {
				t.Fatalf("ineligible file %q: decision = %v", filename, got)
			}
		}
		mirror := a
		mirror.ID = "different indexer ID"
		if got, _ := vote(rt, mirror, a.Name, short); got != runtimeDefer {
			t.Fatalf("repost counted as a third release: %v", got)
		}
	})
}

func TestPlayUsesRuntimeAgreedByShortEpisodeReleases(t *testing.T) {
	const actual = 42 * time.Minute
	h := newHarness(t, []*fakeRelease{
		mkv("r1", 100_000, actual-time.Second),
		mkv("r2", 100_000, actual),
		mkv("r3", 100_000, actual),
	}, []string{"r1", "r2", "r3"})
	h.catalog.titles[epKey].Runtime = 84 * time.Minute
	for i, name := range []string{"Boundary.Bay.S01E01.1080p-GROUPA", "Boundary.Bay.S01E01.720p-GROUPB", "Boundary.Bay.S01E01.1080p-GROUPC"} {
		h.resolver.candidates[i].Name = name
	}
	cat := &namesakeCatalog{fakeCatalog: h.catalog}
	h.m.deps.Catalog = cat
	rec := &rejectCollector{Resolver: h.resolver}
	h.m.deps.Resolver = rec

	ps := h.prepare(owner, epKey, "c1")
	if ps.Info.Duration != actual || cat.updated[epKey] != actual {
		t.Fatalf("played = %v, persisted = %v, want %v", ps.Info.Duration, cat.updated[epKey], actual)
	}
	if len(rec.rejected) != 0 {
		t.Fatalf("agreeing releases were rejected: %v", rec.rejected)
	}
}

// namesakeEpisodeCatalog answers the same-numbered episode's runtimes in
// shows that share the episode's show name, and counts the lookups.
type namesakeEpisodeCatalog struct {
	*fakeCatalog
	runtimes map[core.RatingKey][]time.Duration
	asked    int
}

func (c *namesakeEpisodeCatalog) EpisodeNamesakeRuntimes(_ context.Context, key core.RatingKey) ([]time.Duration, error) {
	c.asked++
	return c.runtimes[key], nil
}

// jojoHarness is the JoJo case: the 1993 OVA's first episode runs 35 minutes
// and the 2012 series' runs 24. Releases named only by the show carry the
// OVA's indexer IDs but hold the series' episode.
func jojoHarness(t *testing.T) (*harness, *core.Title, *namesakeEpisodeCatalog) {
	t.Helper()
	const series = 23*time.Minute + 42*time.Second
	const name = "JoJos.Bizarre.Adventure.S01E01.MULTi.1080p.WEB.x264-"
	rels := []*fakeRelease{
		mkv("series1", 100_000, series),
		mkv("series2", 100_000, series),
		mkv("series3", 100_000, series),
		mkv("ova", 100_000, 35*time.Minute),
	}
	for _, r := range rels {
		r.Name = name + r.ID + ".mkv"
	}
	h := newHarness(t, rels, []string{"series1", "series2", "series3", "ova"})
	for i := range h.resolver.candidates {
		h.resolver.candidates[i].Name = name + rels[i].ID
	}
	ep := h.catalog.titles[epKey]
	ep.ShowTitle, ep.Title, ep.ShowYear, ep.Runtime = "JoJo's Bizarre Adventure", "The Man from the Desert", 1993, 35*time.Minute
	cat := &namesakeEpisodeCatalog{fakeCatalog: h.catalog, runtimes: map[core.RatingKey][]time.Duration{epKey: {24 * time.Minute}}}
	h.m.deps.Catalog = cat
	return h, ep, cat
}

// TestNamesakeEpisodeRuntimeRejectsOtherShow: once a copy confirmed the OVA's
// 35 minutes, several series files agreeing on 24 minutes can't outvote it,
// and the release with the OVA's length plays.
func TestNamesakeEpisodeRuntimeRejectsOtherShow(t *testing.T) {
	h, ep, cat := jojoHarness(t)
	h.m.confirmEpisodeRuntime(ep, core.Release{ID: "earlier", Name: "JoJo.OVA.S01E01.DVD"}, "JoJo.OVA.S01E01.DVD.mkv", 34*time.Minute)

	ps := h.prepare(owner, epKey, "c1")
	if got := ps.Info.Duration; got != ep.Runtime {
		t.Fatalf("played duration = %v, want %v (the same-name series' episode played)", got, ep.Runtime)
	}
	if cat.asked != 1 {
		t.Fatalf("namesake episode lookups = %d, want 1 (cached per episode)", cat.asked)
	}
}

// TestNamesakeEpisodeRuntimeWithoutConfirmation: while no copy confirmed the
// catalogue's length, the check gives no verdict and refuses nothing.
func TestNamesakeEpisodeRuntimeWithoutConfirmation(t *testing.T) {
	h, _, cat := jojoHarness(t)
	rec := &rejectCollector{Resolver: h.resolver}
	h.m.deps.Resolver = rec
	ps := h.prepare(owner, epKey, "c1")
	if got, want := ps.Info.Duration, 23*time.Minute+42*time.Second; got != want {
		t.Fatalf("played duration = %v, want %v", got, want)
	}
	if cat.asked != 0 || len(rec.rejected) != 0 {
		t.Fatalf("lookups = %d, rejected = %v, want neither", cat.asked, rec.rejected)
	}
}

// TestPlayedEpisodeConfirmsRuntime: playing a copy with the catalogue's
// length is what confirms it.
func TestPlayedEpisodeConfirmsRuntime(t *testing.T) {
	h, ep, _ := jojoHarness(t)
	h.resolver.candidates = h.resolver.candidates[3:]
	h.prepare(owner, epKey, "c1")
	if !h.m.episodeRuntimeConfirmed(ep, core.Release{ID: "series1", Name: "JoJos.Bizarre.Adventure.S01E01-A"}) {
		t.Fatal("a played copy of the catalogue's length confirmed nothing")
	}
}

// TestNamesakeEpisodeMismatch: a verdict needs a file that names this one
// episode, another copy that confirmed the length, and names that leave the
// show open.
func TestNamesakeEpisodeMismatch(t *testing.T) {
	const short = 24 * time.Minute
	const show = "JoJos.Bizarre.Adventure."
	for _, tc := range []struct {
		name, release, file string
		want                bool
	}{
		{"single episode", show + "S01E01.1080p-A", show + "S01E01.1080p-A.mkv", true},
		{"file in a pack", show + "S01.1080p-A", show + "S01E01.mkv", true},
		{"named double episode", show + "S01E01E02.1080p-A", show + "S01E01E02.1080p-A.mkv", false},
		{"file names no episode", show + "S01E01.1080p-A", "a8f3c1.mkv", false},
		{"another cut", show + "S01E01.Extended.1080p-A", show + "S01E01.Extended.1080p-A.mkv", false},
		{"pack file names the episode's title", show + "S01.1080p-A", show + "S01E01.The.Man.from.the.Desert.mkv", false},
		{"the confirming copy itself", show + "S01E01.1080p-OK", show + "S01E01.1080p-OK.mkv", false},
	} {
		h, ep, _ := jojoHarness(t)
		h.m.confirmEpisodeRuntime(ep, core.Release{Name: show + "S01E01.1080p-OK"}, show+"S01E01.1080p-OK.mkv", ep.Runtime)
		if got := h.m.namesakeEpisodeMismatch(t.Context(), ep, core.Release{Name: tc.release}, tc.file, short); got != tc.want {
			t.Errorf("%s: mismatch = %v, want %v", tc.name, got, tc.want)
		}
	}

	h, ep, _ := jojoHarness(t)
	plain := core.Release{Name: show + "S01E01.1080p-A"}
	// A broadcast slot in the catalogue: every file is shorter, none confirms.
	for range 3 {
		h.m.confirmEpisodeRuntime(ep, plain, show+"S01E01.1080p-A.mkv", short)
	}
	if h.m.namesakeEpisodeMismatch(t.Context(), ep, core.Release{Name: show + "S01E01.1080p-B"}, show+"S01E01.1080p-B.mkv", short) {
		t.Error("files of another length confirmed the catalogue's")
	}
	// The catalogue changed after a copy confirmed its earlier length.
	h.m.confirmEpisodeRuntime(ep, plain, show+"S01E01.1080p-A.mkv", ep.Runtime)
	moved := *ep
	moved.Runtime = 50 * time.Minute
	if h.m.episodeRuntimeConfirmed(&moved, core.Release{Name: show + "S01E01.1080p-B"}) {
		t.Error("an earlier length still counts after the catalogue changed")
	}
}

// TestProbeFitsNamesakeEpisode keeps the check narrow: it only fires when the
// two shows' episodes clearly differ in length and the file fits the other.
func TestProbeFitsNamesakeEpisode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		want, probed time.Duration
		others       []time.Duration
		fits         bool
	}{
		{"OVA asked, series file", 35 * time.Minute, 23*time.Minute + 42*time.Second, []time.Duration{24 * time.Minute}, true},
		{"OVA asked, OVA file", 35 * time.Minute, 34 * time.Minute, []time.Duration{24 * time.Minute}, false},
		{"same-length shows (The Office US and UK)", 22 * time.Minute, 21 * time.Minute, []time.Duration{23 * time.Minute}, false},
		{"same-length namesake, file fits neither", 22 * time.Minute, 45 * time.Minute, []time.Duration{23 * time.Minute}, false},
		{"file fits neither show", 35 * time.Minute, 60 * time.Minute, []time.Duration{24 * time.Minute}, false},
		{"no namesake episode", 35 * time.Minute, 24 * time.Minute, nil, false},
		{"unknown runtime", 0, 24 * time.Minute, []time.Duration{24 * time.Minute}, false},
	} {
		if got := probeFitsNamesakeEpisode(tc.want, tc.others, tc.probed); got != tc.fits {
			t.Errorf("%s: fits namesake = %v, want %v", tc.name, got, tc.fits)
		}
	}
}

// TestReleaseNamesEpisodeShow: a release or file that names the series year
// or one of the episode's own titles already identifies the show.
func TestReleaseNamesEpisodeShow(t *testing.T) {
	ep := &core.Title{Type: core.TypeEpisode, ShowTitle: "JoJo's Bizarre Adventure", ShowYear: 1993, Season: 1, Episode: 1,
		Title: "L'Homme du desert", EnglishTitle: "The Man from the Desert"}
	for _, tc := range []struct {
		release, file string
		want          bool
	}{
		{"JoJos.Bizarre.Adventure.E01.MULTi.1080p.WEB.x264-AMB3R", "a8f3c1.mkv", false},
		{"JoJos.Bizarre.Adventure.1993.S01E01.1080p.BluRay.x264-GROUP", "a8f3c1.mkv", true},
		{"JoJos.Bizarre.Adventure.S01E01.The.Man.from.the.Desert.1080p-GROUP", "a8f3c1.mkv", true},
		{"JoJos.Bizarre.Adventure.S01.1080p-GROUP", "JoJos.Bizarre.Adventure.S01E01.The.Man.from.the.Desert.mkv", true},
	} {
		if got := releaseNamesEpisodeShow(ep, core.Release{Name: tc.release}, tc.file); got != tc.want {
			t.Errorf("%s / %s: names the show = %v, want %v", tc.release, tc.file, got, tc.want)
		}
	}
}

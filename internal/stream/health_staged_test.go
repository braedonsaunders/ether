package stream

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// stagedGateFetcher holds the background stage's STATs until gate closes and
// records which articles the background stage checked.
type stagedGateFetcher struct {
	*fakeFetcher
	gate chan struct{}
	mu   sync.Mutex
	bg   []string
}

func (g *stagedGateFetcher) Stat(ctx context.Context, id string) (bool, error) {
	if ctx.Value(stagedBackgroundKey{}) != nil {
		g.mu.Lock()
		g.bg = append(g.bg, id)
		g.mu.Unlock()
		select {
		case <-g.gate:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return g.fakeFetcher.Stat(ctx, id)
}

func (g *stagedGateFetcher) background() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.bg)
}

func stagedDoc(t *testing.T, f *fakeFetcher) []byte {
	t.Helper()
	// 400 articles: a 40-sample spread, a 12-article head and two BODY probes.
	return post(t, f, 10_000, postFile{name: "staged.mkv", data: mkvBytes(7, 4_000_000)})
}

func stagedOpts() Options { return Options{HealthSamples: 40, HealthParallel: 4} }

func unstagedSamples(t *testing.T) int {
	t.Helper()
	f := newFakeFetcher()
	doc := stagedDoc(t, f)
	e := newTestEngine(t, f, nil, stagedOpts())
	if ok, err := e.CheckRelease(context.Background(), "staged", doc); !ok || err != nil {
		t.Fatalf("unstaged CheckRelease = %v %v", ok, err)
	}
	tr := e.HealthTimings()
	if tr.Background || tr.Stage2Samples != 0 || tr.Stage1Samples != tr.Samples {
		t.Fatalf("unstaged trace = %+v", tr)
	}
	return tr.Samples
}

func TestStagedHealthPassesBeforeBackgroundStage(t *testing.T) {
	want := unstagedSamples(t)
	f := newFakeFetcher()
	doc := stagedDoc(t, f)
	gated := &stagedGateFetcher{fakeFetcher: f, gate: make(chan struct{})}
	e := newTestEngine(t, gated, nil, stagedOpts())
	done := make(chan core.StagedHealthResult, 1)
	ctx := core.WithStagedHealth(context.Background(), &core.StagedHealth{Done: func(r core.StagedHealthResult) { done <- r }})
	// The background stage is held at its first STAT: the verdict must not
	// wait for it.
	ok, err := e.CheckRelease(ctx, "staged", doc)
	if !ok || err != nil {
		t.Fatalf("staged CheckRelease = %v %v", ok, err)
	}
	tr := e.HealthTimings()
	if !tr.Background || tr.Stage1Samples == 0 || tr.Stage2Samples == 0 || tr.Stage1Samples+tr.Stage2Samples != want {
		t.Fatalf("staged trace = %+v, want %d samples over both stages", tr, want)
	}
	if tr.BodyProbes != 2 {
		t.Fatalf("first stage BODY probes = %d, want both", tr.BodyProbes)
	}
	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	if err := e.AwaitStagedHealth(short, "staged"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AwaitStagedHealth while pending = %v", err)
	}
	cancel()
	close(gated.gate)
	r := <-done
	if r.Err != nil || r.Damaged() || r.Samples != tr.Stage2Samples {
		t.Fatalf("background result = %+v, want %d healthy samples", r, tr.Stage2Samples)
	}
	if err := e.AwaitStagedHealth(context.Background(), "staged"); err != nil {
		t.Fatalf("AwaitStagedHealth after pass = %v", err)
	}
}

func TestStagedHealthBackgroundDamage(t *testing.T) {
	// Learn which articles the background stage checks.
	probe := &stagedGateFetcher{fakeFetcher: newFakeFetcher(), gate: make(chan struct{})}
	close(probe.gate)
	doc := stagedDoc(t, probe.fakeFetcher)
	e0 := newTestEngine(t, probe, nil, stagedOpts())
	done0 := make(chan core.StagedHealthResult, 1)
	if ok, err := e0.CheckRelease(core.WithStagedHealth(context.Background(), &core.StagedHealth{Done: func(r core.StagedHealthResult) { done0 <- r }}), "staged", doc); !ok || err != nil {
		t.Fatalf("probe CheckRelease = %v %v", ok, err)
	}
	<-done0
	bg := probe.background()
	if len(bg) == 0 {
		t.Fatal("background stage checked nothing")
	}

	f := newFakeFetcher()
	doc = stagedDoc(t, f)
	f.setMissing(bg[len(bg)/2])
	gated := &stagedGateFetcher{fakeFetcher: f, gate: make(chan struct{})}
	close(gated.gate)
	e := newTestEngine(t, gated, nil, stagedOpts())
	done := make(chan core.StagedHealthResult, 1)
	ctx := core.WithStagedHealth(context.Background(), &core.StagedHealth{Done: func(r core.StagedHealthResult) { done <- r }})
	if ok, err := e.CheckRelease(ctx, "damaged", doc); !ok || err != nil {
		t.Fatalf("first stage = %v %v, want healthy", ok, err)
	}
	r := <-done
	if !r.Damaged() || r.Evidence == nil {
		t.Fatalf("background result = %+v, want damage", r)
	}
	if err := e.AwaitStagedHealth(context.Background(), "damaged"); !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("AwaitStagedHealth = %v, want missing article", err)
	}
	// The same release fails an unstaged check: the staged verdict only
	// moved the failure after the point Play may start.
	f2 := newFakeFetcher()
	doc2 := stagedDoc(t, f2)
	f2.setMissing(bg[len(bg)/2])
	e2 := newTestEngine(t, f2, nil, stagedOpts())
	if ok, err := e2.CheckRelease(context.Background(), "damaged", doc2); ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("unstaged CheckRelease = %v %v, want missing", ok, err)
	}
}

func TestStagedHealthFirstStageFailureIsUnchanged(t *testing.T) {
	f := newFakeFetcher()
	doc := stagedDoc(t, f)
	f.setMissing(postID("staged.mkv", 400)) // the last article is always in the first stage
	e := newTestEngine(t, f, nil, stagedOpts())
	called := make(chan struct{}, 1)
	ctx := core.WithStagedHealth(context.Background(), &core.StagedHealth{Done: func(core.StagedHealthResult) { called <- struct{}{} }})
	ok, err := e.CheckRelease(ctx, "gone", doc)
	if ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("CheckRelease = %v %v, want missing", ok, err)
	}
	if tr := e.HealthTimings(); tr.Background {
		t.Fatalf("trace = %+v, want no background stage", tr)
	}
	e.wg.Wait()
	select {
	case <-called:
		t.Fatal("Done called for a failed first stage")
	default:
	}
	if err := e.AwaitStagedHealth(context.Background(), "gone"); err != nil {
		t.Fatalf("AwaitStagedHealth = %v, want nothing pending", err)
	}
}

func TestStagedHealthQuickRecheck(t *testing.T) {
	want := unstagedSamples(t)
	f := newFakeFetcher()
	doc := stagedDoc(t, f)
	e := newTestEngine(t, f, nil, stagedOpts())
	done := make(chan core.StagedHealthResult, 1)
	ctx := core.WithStagedHealth(context.Background(), &core.StagedHealth{Quick: true, Done: func(r core.StagedHealthResult) { done <- r }})
	if ok, err := e.CheckRelease(ctx, "quick", doc); !ok || err != nil {
		t.Fatalf("quick CheckRelease = %v %v", ok, err)
	}
	tr := e.HealthTimings()
	if !tr.Quick || !tr.Background || tr.BodyProbes != 1 || tr.Stage1Samples+tr.Stage2Samples != want {
		t.Fatalf("quick trace = %+v, want one BODY probe and %d samples overall", tr, want)
	}
	r := <-done
	if r.Err != nil || r.Samples != tr.Stage2Samples {
		t.Fatalf("quick background = %+v", r)
	}
	// The second BODY probe ran in the background, on the prefetch lane.
	if f.prio(core.PriorityPrefetch) == 0 {
		t.Fatal("background BODY probe not on the prefetch lane")
	}
}

func TestSplitHealthProbesKeepsTheWholeSample(t *testing.T) {
	mk := func(name string, n int) *postedFile {
		f := &nzb.File{Name: name}
		for i := 1; i <= n; i++ {
			f.Segments = append(f.Segments, nzb.Segment{Number: i, MessageID: name + "x"})
		}
		return newPostedFile(0, f, 0, nil)
	}
	e := newTestEngine(t, newFakeFetcher(), nil, Options{HealthSamples: 12})
	for _, files := range [][]*postedFile{
		{mk("a", 3)},
		{mk("a", 100)},
		{mk("a", 70_000)},
		{mk("a", 4000), mk("b", 4000), mk("c", 17)},
	} {
		plan, spreadLen := e.healthProbes(files, 0)
		var firstLen int
		for _, quick := range []bool{false, true} {
			first, rest := splitHealthProbes(plan, files, spreadLen, quick)
			if len(first)+len(rest) != len(plan) {
				t.Fatalf("split %d+%d of %d", len(first), len(rest), len(plan))
			}
			seen := map[slotRef]bool{}
			for _, p := range append(slices.Clone(first), rest...) {
				if seen[p.ref] {
					t.Fatalf("probe %+v in both stages", p.ref)
				}
				seen[p.ref] = true
			}
			for _, p := range plan {
				if !seen[p.ref] {
					t.Fatalf("probe %+v dropped", p.ref)
				}
			}
			bodies := 0
			for _, p := range first {
				if p.body {
					bodies++
				}
			}
			last := files[len(files)-1]
			if !slices.ContainsFunc(first, func(p healthProbe) bool { return p.ref == slotRef{last, last.numSlots() - 1} }) {
				t.Fatal("last article not in the first stage")
			}
			for _, ref := range withHead(nil, files, scaledHeadSlots(totalSlots(files))) {
				if !slices.ContainsFunc(first, func(p healthProbe) bool { return p.ref == ref }) {
					t.Fatalf("head article %+v not in the first stage", ref)
				}
			}
			allBodies := 0
			for _, p := range plan {
				if p.body {
					allBodies++
				}
			}
			switch {
			case !quick && bodies != allBodies:
				t.Fatalf("first stage BODY probes = %d of %d", bodies, allBodies)
			case quick && allBodies > 0 && bodies != 1:
				t.Fatalf("quick first stage BODY probes = %d", bodies)
			}
			if !quick {
				firstLen = len(first)
			} else if len(first) > firstLen {
				t.Fatalf("quick first stage %d larger than staged %d", len(first), firstLen)
			}
		}
	}
}

func totalSlots(files []*postedFile) int {
	n := 0
	for _, pf := range files {
		n += pf.numSlots()
	}
	return n
}

func TestStagedHealthConcurrentChecksAndClose(t *testing.T) {
	f := newFakeFetcher()
	doc := stagedDoc(t, f)
	gated := &stagedGateFetcher{fakeFetcher: f, gate: make(chan struct{})}
	e := New(gated, nil, stagedOpts(), nil)
	results := make(chan core.StagedHealthResult, 8)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctx := core.WithStagedHealth(context.Background(), &core.StagedHealth{Done: func(r core.StagedHealthResult) { results <- r }})
			if ok, err := e.CheckRelease(ctx, "shared", doc); !ok || err != nil {
				t.Errorf("CheckRelease = %v %v", ok, err)
			}
		}()
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
			defer cancel()
			_ = e.AwaitStagedHealth(ctx, "shared")
			_ = e.HealthTimings()
		}()
	}
	wg.Wait()
	// Closing the engine ends the held background stages without a
	// damage verdict.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if r := <-results; r.Damaged() || r.Err == nil {
			t.Fatalf("closed background stage = %+v, want a transient error", r)
		}
	}
	if err := e.AwaitStagedHealth(context.Background(), "shared"); err != nil {
		t.Fatalf("AwaitStagedHealth after close = %v", err)
	}
}

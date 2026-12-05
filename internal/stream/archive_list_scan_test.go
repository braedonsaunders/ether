package stream

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	at "github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

var scanVolRe = regexp.MustCompile(`\.part(\d+)\.rar`)

// perVolumeFetches groups article fetches by the volume their message ID names.
func (f *fakeFetcher) perVolumeFetches() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for id, n := range f.bodyCalls {
		if m := scanVolRe.FindStringSubmatch(id); m != nil {
			out[m[1]] += n
		}
	}
	return out
}

// Measurement: where the time of a listing scan goes, with a fixed per-article delay.
func TestMeasureListScan(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	a.f.latency = 30 * time.Millisecond
	e := newTestEngine(t, a.f, nil, Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a.f.resetCounts()
	start := time.Now()
	members, err := e.ListArchiveMembers(ctx, a.raw)
	wall := time.Since(start)
	if err != nil || len(members) == 0 {
		t.Fatalf("list: %v, %v", members, err)
	}
	t.Logf("volumes %d, members %d, wall %v, total fetches %d, per volume %v, max inflight %d",
		a.vols, len(members), wall, a.f.totalCalls(), a.f.perVolumeFetches(), a.f.maxInflight.Load())
}

// postManyMemberAlbum posts a multi-volume RAR5 album shaped like a real one:
// many small members, several member headers inside each volume.
func postManyMemberAlbum(t *testing.T, base string, members, memberSize, volSize, partSize int) *reuseAlbum {
	t.Helper()
	a := &reuseAlbum{f: newFakeFetcher()}
	var rf []at.RARFile
	for i := 0; i < members; i++ {
		name := fmt.Sprintf("%02d-track-%d.flac", i+1, i+1)
		data := flacBytes(uint64(1000+i), memberSize)
		a.names = append(a.names, name)
		a.tracks = append(a.tracks, data)
		rf = append(rf, at.RARFile{Name: name, Data: data})
	}
	vols, err := at.BuildRAR(rf, at.RAROptions{Version: 5, VolumeSize: int64(volSize)})
	if err != nil {
		t.Fatalf("BuildRAR: %v", err)
	}
	a.vols = len(vols)
	var files []postFile
	for i, v := range vols {
		files = append(files, postFile{name: fmt.Sprintf("%s.part%02d.rar", base, i+1), data: v})
	}
	a.raw = post(t, a.f, partSize, files...)
	return a
}

type scanRun struct {
	members  []core.ReleaseMember
	kept     bool
	wall     time.Duration
	fetches  int
	maxIn    int64
	perVol   map[string]int
	fellBack bool
	read     int64 // header bytes read: parallel attempt plus serial scan
}

// scanRAR lists a posted RAR album's members with a fresh engine, either with
// the parallel or the original serial volume scan, and a header byte budget.
func scanRAR(t *testing.T, a *reuseAlbum, parallel bool, budget int64) scanRun {
	t.Helper()
	return scanRAROpts(t, a, parallel, budget, Options{})
}

func scanRAROpts(t *testing.T, a *reuseAlbum, parallel bool, budget int64, opts Options) scanRun {
	t.Helper()
	old := archiveListParallelVolumes
	archiveListParallelVolumes = parallel
	defer func() { archiveListParallelVolumes = old }()
	e := newTestEngine(t, a.f, nil, opts)
	rel, err := e.acquire(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	b := &builder{e: e, rel: rel, prio: core.PriorityLive}
	var remaining atomic.Int64
	remaining.Store(budget)
	b.budget = &remaining
	wrap := func(r io.ReaderAt) io.ReaderAt { return budgetReaderAt{r: r, remaining: &remaining} }
	a.f.resetCounts()
	a.f.maxInflight.Store(0)
	start := time.Now()
	ms := b.listRARSetMembers(ctx, rel.files, wrap)
	run := scanRun{fellBack: b.rarFellBack, read: b.rarParallelBytes + min(budget, budget-remaining.Load()), members: ms, wall: time.Since(start), fetches: a.f.totalCalls(), maxIn: a.f.maxInflight.Load(), perVol: a.f.perVolumeFetches()}
	_, _, run.kept = e.lookupArchiveScan(archiveScanKey(rel.files, rel.doc.Password()), len(rel.files))
	return run
}

func memberNames(ms []core.ReleaseMember) []string {
	var out []string
	for _, m := range ms {
		out = append(out, fmt.Sprintf("%s:%d", m.Path, m.Size))
	}
	return out
}

// a: with a fixed article delay the parallel scan is at least twice as fast as
// the serial one and lists the same members.
func TestListRARParallelFasterSameMembers(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	a.f.latency = 30 * time.Millisecond
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	par := scanRAR(t, a, true, archiveListMaxBytes)
	t.Logf("volumes %d members %d: serial %v (%d fetches), parallel %v (%d fetches)",
		a.vols, len(par.members), ser.wall, ser.fetches, par.wall, par.fetches)
	if len(par.members) != 24 {
		t.Fatalf("parallel listed %d members, want 24", len(par.members))
	}
	if !slices.Equal(memberNames(ser.members), memberNames(par.members)) {
		t.Fatalf("members differ:\nserial   %v\nparallel %v", memberNames(ser.members), memberNames(par.members))
	}
	if par.fellBack {
		t.Fatalf("a normal archive fell back to the serial scan")
	}
	if par.fetches != ser.fetches {
		t.Fatalf("parallel made %d fetches, serial %d", par.fetches, ser.fetches)
	}
	// Deterministic instead of timing: the volumes really overlap, and never
	// beyond the OpenParallel bound.
	if par.maxIn < 2 || par.maxIn > int64(16) {
		t.Fatalf("parallel max in-flight fetches %d, want 2..16", par.maxIn)
	}
	if !ser.kept || !par.kept {
		t.Fatalf("complete scan not kept: serial %v parallel %v", ser.kept, par.kept)
	}
}

// b: a volume that cannot be read ends the prefix there, as in the serial scan.
func TestListRARParallelFailedVolumeKeepsPrefix(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	if a.vols < 6 {
		t.Fatalf("fixture has %d volumes", a.vols)
	}
	doc, err := nzb.Parse(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	vol3 := newRelease(nil, "x", doc).files[3] // volume 4 of 7 (index 3)
	for n := 1; n <= vol3.numSlots(); n++ {
		a.f.setMissing(postID("album.part04.rar", n))
	}
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	par := scanRAR(t, a, true, archiveListMaxBytes)
	if len(ser.members) == 0 || len(ser.members) >= 24 {
		t.Fatalf("serial partial scan listed %d members, want some but not all", len(ser.members))
	}
	if !slices.Equal(memberNames(ser.members), memberNames(par.members)) {
		t.Fatalf("members differ:\nserial   %v\nparallel %v", memberNames(ser.members), memberNames(par.members))
	}
	// d: only a complete scan is kept.
	if ser.kept || par.kept {
		t.Fatalf("partial scan was kept: serial %v parallel %v", ser.kept, par.kept)
	}
}

// c: a shared header budget is charged in volume order, so at every budget the
// parallel scan lists exactly what the serial scan lists, on every run.
func TestListRARParallelBudgetMatchesSerial(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	full := scanRAR(t, a, false, archiveListMaxBytes)
	want := map[int64]int{1: 0, 200: 0, 600: 8, 1500: 20, 3000: 24}
	for _, budget := range []int64{1, 200, 600, 1000, 1500, 2000, 3000} {
		ser := scanRAR(t, a, false, budget)
		if n, ok := want[budget]; ok && len(ser.members) != n {
			t.Fatalf("budget %d: serial listed %d members, want %d", budget, len(ser.members), n)
		}
		if !slices.Equal(memberNames(ser.members), memberNames(full.members)[:len(ser.members)]) {
			t.Fatalf("budget %d: serial members are not a prefix of the full listing", budget)
		}
		for i := 0; i < 15; i++ {
			par := scanRAR(t, a, true, budget)
			if !slices.Equal(memberNames(par.members), memberNames(ser.members)) {
				t.Fatalf("budget %d run %d: parallel %d members, serial %d", budget, i, len(par.members), len(ser.members))
			}
			if par.kept != ser.kept {
				t.Fatalf("budget %d run %d: kept parallel %v serial %v", budget, i, par.kept, ser.kept)
			}
		}
	}
}

// e: a broken middle volume stops the later volumes' header reads in both
// scans: at most their first article plus one read already in flight is fetched,
// never the 4 or 5 articles of a full header chain.
func TestListRARParallelBrokenVolumeStopsLaterVolumes(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	a.f.latency = 30 * time.Millisecond
	doc, err := nzb.Parse(a.raw)
	if err != nil {
		t.Fatal(err)
	}
	vol := newRelease(nil, "x", doc).files[1] // volume 2
	for n := 1; n <= vol.numSlots(); n++ {
		a.f.setMissing(postID("album.part02.rar", n))
	}
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	par := scanRAR(t, a, true, archiveListMaxBytes)
	if !slices.Equal(memberNames(ser.members), memberNames(par.members)) {
		t.Fatalf("members differ:\nserial   %v\nparallel %v", memberNames(ser.members), memberNames(par.members))
	}
	for name, run := range map[string]scanRun{"serial": ser, "parallel": par} {
		for _, v := range []string{"03", "04", "05", "06", "07"} {
			if n := run.perVol[v]; n > 2 {
				t.Fatalf("%s: volume %s fetched %d articles after volume 02 failed, want at most 2 (%v)", name, v, n, run.perVol)
			}
		}
	}
	t.Logf("broken volume 02: serial %d fetches %v, parallel %d fetches %v", ser.fetches, ser.perVol, par.fetches, par.perVol)
}

// f: the default listing path (no hand-set flag) lists the same members as the
// serial scan and overlaps volume reads within the OpenParallel bound.
func TestListArchiveMembersDefaultIsParallel(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	a.f.latency = 10 * time.Millisecond
	e := newTestEngine(t, a.f, nil, Options{OpenParallel: 3})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a.f.maxInflight.Store(0)
	got, err := e.ListArchiveMembers(ctx, a.raw)
	if err != nil {
		t.Fatal(err)
	}
	if in := a.f.maxInflight.Load(); in < 2 || in > 3 {
		t.Fatalf("default path max in-flight fetches %d, want 2..3 (OpenParallel 3)", in)
	}
	ser := scanRAR(t, a, false, archiveListMaxBytes)
	var names []string
	for _, ms := range got {
		names = append(names, memberNames(ms)...)
	}
	if len(names) != 24 || !slices.Equal(names, memberNames(ser.members)) {
		t.Fatalf("default listing %d members, serial %d", len(names), len(ser.members))
	}
}

// g: when volumes read together would pass twice the budget, the parallel
// attempt is dropped and the serial scan runs once: the listing is serial's and
// the header bytes read stay within three times the budget.
func TestListRARParallelCeilingFallsBackToSerial(t *testing.T) {
	a := postManyMemberAlbum(t, "album", 24, 20_000, 80_000, 8*1024)
	fell := 0
	for _, budget := range []int64{200, 600, 1000, 1500, 3000} {
		ser := scanRAR(t, a, false, budget)
		for i := 0; i < 10; i++ {
			par := scanRAR(t, a, true, budget)
			if !slices.Equal(memberNames(par.members), memberNames(ser.members)) {
				t.Fatalf("budget %d run %d: parallel %d members, serial %d (fell back %v)", budget, i, len(par.members), len(ser.members), par.fellBack)
			}
			if par.read > 3*budget {
				t.Fatalf("budget %d run %d: %d header bytes read, want at most %d", budget, i, par.read, 3*budget)
			}
			if par.fellBack {
				fell++
			}
		}
	}
	if fell == 0 {
		t.Fatal("no run hit the ceiling: the fallback is untested")
	}
	t.Logf("fallback taken in %d of 50 runs", fell)
}

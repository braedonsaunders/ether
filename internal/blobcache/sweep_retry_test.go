package blobcache

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/segcache"
)

// A nonempty directory makes Remove fail even for a privileged user.
func blockUnlink(t *testing.T, path string) func() {
	t.Helper()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(path, "child")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(child); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSweepAfterFailedUnlink(t *testing.T) {
	for _, mode := range []string{"lru", "adaptive"} {
		for _, kind := range []string{"blob", "partial"} {
			actions := []string{"retry", "next file", "reopen", "one minute", "another minute"}
			if kind == "blob" {
				actions = append(actions, "republish", "size only")
			}
			for _, action := range actions {
				t.Run(mode+"/"+kind+"/"+action, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkSweepAfterFailedUnlink(t, mode, kind, action)
					})
				})
			}
		}
	}
}

func sweepCache(t *testing.T, budget int64, mode string, clock func() time.Time) (*segcache.Cache, *Cache, *Namespace) {
	t.Helper()
	ctx := t.Context()
	seg, err := segcache.Open(t.TempDir(), budget, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seg.Close() })
	if err := seg.Account(ctx); err != nil {
		t.Fatal(err)
	}
	seg.SetPolicy(segcache.Policy{Mode: mode, ReplayBoost: time.Hour})
	files, err := Open(t.TempDir(), Options{Unified: true, SweepPeriod: -1, Now: clock,
		PoolCapacity: seg.MediaFileCapacity, PrepareFileRoom: seg.PrepareFileRoom, MakeFileRoom: seg.MakeFileRoom})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { files.Close() })
	seg.SetFilePool(files)
	return seg, files, files.Namespace("games", Quota{})
}

func sweepFile(t *testing.T, ns *Namespace, kind string, size int) (Ref, string) {
	t.Helper()
	ctx := t.Context()
	var path string
	var ref Ref
	if kind == "partial" {
		p, err := ns.OpenPartial(ctx, "first")
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Reset(PartialMeta{ETag: `"first"`, ContentLength: int64(size * 2)}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Writer(ctx).Write(make([]byte, size)); err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		path = ns.partialDataPath(p.id)
	} else {
		var err error
		ref, err = ns.Put(ctx, "first", bytes.NewReader(bytes.Repeat([]byte{1}, size)), int64(size))
		if err != nil {
			t.Fatal(err)
		}
		hash, _ := ref.Hash()
		path = ns.blobPath(hash)
	}
	return ref, path
}

func checkSweepAfterFailedUnlink(t *testing.T, mode, kind, action string) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	seg, files, ns := sweepCache(t, 1000, mode, func() time.Time { return now })
	putFile := func(key string, b byte) Ref {
		t.Helper()
		ref, err := ns.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte{b}, 20)), 20)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	ref, path := sweepFile(t, ns, kind, 20)
	restore := blockUnlink(t, path)
	if err := seg.Put("large", 0, make([]byte, 1000)); !errors.Is(err, segcache.ErrPoolFull) {
		t.Fatalf("admission with stuck %s: %v", kind, err)
	}
	if action == "one minute" || action == "another minute" {
		checkSweepRetryMinute(t, seg, files, &now, restore, action == "another minute")
		return
	}
	if action == "size only" { // no use, so the file stays out
		restore()
		reader, err := ns.open(ref, false)
		if err != nil {
			t.Fatal(err)
		}
		reader.Close()
		restore = blockUnlink(t, path)
	}
	reused := action == "reopen" || action == "republish"
	if reused {
		restore()
		if action == "republish" {
			putFile("first", 1)
		} else if kind == "partial" {
			p, err := ns.OpenPartial(ctx, "first")
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		} else {
			reader, err := ns.Open(ref)
			if err != nil {
				t.Fatal(err)
			}
			reader.Close()
		}
	}
	// Only the first segment predates the second file. With 60 bytes
	// available the sweep must stop before it reaches its 860 byte goal.
	old := 90
	if action == "next file" {
		old = 60
	}
	time.Sleep(time.Second)
	if err := seg.Put("old", 0, make([]byte, old)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	now = time.Now()
	putFile("second", 2)
	time.Sleep(time.Second)
	for i, size := range []int{200, 750 - old} {
		if err := seg.Put("new", i, make([]byte, size)); err != nil {
			t.Fatal(err)
		}
	}
	synctest.Wait()
	want := 950 - old
	if reused {
		want = 950
	}
	if got, _ := seg.SegmentUsage(); got != int64(want) {
		t.Fatalf("after sweep: %d segment bytes, want %d", got, want)
	}
	if used, _, err := files.FileUsage(); err != nil || used != 40 {
		t.Fatalf("sweep changed file usage: %d bytes, want 40: %v", used, err)
	}
	if reused {
		return
	}
	restore()
	now = now.Add(time.Minute)
	if err := seg.Put("new", 2, make([]byte, 970-want)); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	if used, _, err := files.FileUsage(); err != nil || used != 20 {
		t.Fatalf("after retry: %d file bytes, want 20: %v", used, err)
	}
	if _, ok := ns.LookupKey("second"); !ok {
		t.Fatal("retry evicted the newer file")
	}
}

// With just one file, small writes never reach capacity once a deletion has
// failed, so it's the sweep that has to try again.
func checkSweepRetryMinute(t *testing.T, seg *segcache.Cache, files *Cache, now *time.Time, restore func(), failAgain bool) {
	t.Helper()
	time.Sleep(time.Second) // film segments are newer than the file
	next := 0
	write := func(count, want int) {
		t.Helper()
		for range count {
			if err := seg.Put("film", next, make([]byte, 10)); err != nil {
				t.Fatal(err)
			}
			next++
			synctest.Wait()
		}
		if got, _ := seg.SegmentUsage(); got != int64(want) {
			t.Fatalf("after %d segments: %d bytes, want %d", next, got, want)
		}
	}
	write(93, 880)
	if failAgain {
		*now = now.Add(time.Minute)
		write(9, 920) // the sweep tried the file again and went on
		if err := seg.Put("film", next, make([]byte, 20)); err != nil {
			t.Fatal(err)
		}
		next++
		synctest.Wait()
		write(0, 880)
	}
	restore()
	*now = now.Add(time.Minute - time.Nanosecond)
	write(5, 880)
	*now = now.Add(time.Nanosecond)
	write(5, 900) // the sweep deletes the file itself
	write(4, 940)
	write(1, 900)
	if used, _, err := files.FileUsage(); err != nil || used != 0 || seg.AdmissibleRoom() != 49 {
		t.Fatalf("after retry: %d bytes of files, room %d, err %v", used, seg.AdmissibleRoom(), err)
	}
}

// One film segment every six seconds for five hours. No other write wakes
// the worker or makes room after a deletion fails at capacity.
func TestSweepFiveHoursWithStuckFile(t *testing.T) {
	for _, mode := range []string{"lru", "adaptive"} {
		for _, kind := range []string{"blob", "partial"} {
			for _, other := range []string{"alone", "newer"} {
				for _, size := range []int{10, 300, 800, 5000} {
					t.Run(fmt.Sprintf("%s/%s/%s/%d", mode, kind, other, size), func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							checkFilmWrites(t, mode, kind, other == "newer", size)
						})
					})
				}
			}
		}
	}
}

func checkFilmWrites(t *testing.T, mode, kind string, newer bool, size int) {
	t.Helper()
	seg, files, ns := sweepCache(t, 10000, mode, time.Now)
	_, path := sweepFile(t, ns, kind, size)
	restore := blockUnlink(t, path)
	if newer {
		time.Sleep(time.Second)
		if _, err := ns.Put(t.Context(), "second", bytes.NewReader(make([]byte, 200)), 200); err != nil {
			t.Fatal(err)
		}
	}
	// The sweep stops once at the oldest file, from 95% through 100% at 1% per
	// write. After its deletion has failed, no sweep waits for it again.
	const writes = 3000
	failed, noRoom := 0, 0
	for i := range writes {
		time.Sleep(6 * time.Second)
		if err := seg.Put("film", i, make([]byte, 100)); err != nil {
			failed++
		}
		synctest.Wait()
		if seg.AdmissibleRoom() == 0 {
			noRoom++
		}
	}
	if failed != 0 || noRoom > 6 {
		t.Errorf("of %d writes %d failed and %d left no room", writes, failed, noRoom)
	}
	if used, _, err := files.FileUsage(); err != nil || used != int64(size) {
		t.Errorf("before recovery: %d file bytes, want only the stuck %d: %v", used, size, err)
	}
	err := files.WithAllocation(t.Context(), func(_, _ int64, list segcache.FileCandidates) error {
		candidates, err := list()
		for _, file := range candidates { // the minute may just be over
			if file.FailedAt.IsZero() {
				t.Error("the stuck file is offered like one that never failed")
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	restore()
	time.Sleep(time.Minute)
	for i := range 20 {
		if err := seg.Put("film", writes+i, make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
	}
	if used, _, err := files.FileUsage(); err != nil || used != 0 || seg.AdmissibleRoom() == 0 {
		t.Fatalf("after recovery: %d file bytes, room %d: %v", used, seg.AdmissibleRoom(), err)
	}
}

// Each sweep tries one stuck file. More of them than a write would try must not
// end it, and once they can be deleted their turn comes.
func TestSweepWithManyStuckFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		seg, files, ns := sweepCache(t, 10000, "lru", time.Now)
		const stuck = maxStuckFiles + 4
		var restore []func()
		for i := range stuck {
			ref, err := ns.Put(t.Context(), fmt.Sprint(i), bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 10)), 10)
			if err != nil {
				t.Fatal(err)
			}
			hash, _ := ref.Hash()
			restore = append(restore, blockUnlink(t, ns.blobPath(hash)))
			time.Sleep(time.Second) // a fixed order of use
		}
		tries := func() map[string]time.Time {
			ns.mu.Lock()
			defer ns.mu.Unlock()
			at := make(map[string]time.Time)
			for id, e := range ns.blobs {
				at[id] = e.unlinkFailedAt
			}
			return at
		}
		next := 0
		write := func(count int, every time.Duration) (failed, noRoom int) {
			for range count {
				before := tries()
				time.Sleep(every)
				if err := seg.Put("film", next, make([]byte, 100)); err != nil {
					failed++
				}
				next++
				synctest.Wait()
				if seg.AdmissibleRoom() == 0 {
					noRoom++
				}
				after, tried := tries(), 0
				for id, at := range before {
					if !after[id].Equal(at) { // tried again, or gone
						tried++
					}
				}
				if every == time.Minute && tried > 1 {
					t.Errorf("one sweep tried %d files", tried)
				}
			}
			return failed, noRoom
		}
		write(110, 6*time.Second) // finds out about them
		// All are due again at each of these.
		if failed, noRoom := write(500, time.Minute); failed != 0 || noRoom != 0 {
			t.Errorf("%d writes failed and %d left no room", failed, noRoom)
		}
		// The oldest stays stuck. It must not take the turn of the others.
		for _, f := range restore[1:] {
			f()
		}
		// At least one sweep in six writes.
		if failed, noRoom := write(6*2*stuck, time.Minute); failed != 0 || noRoom != 0 {
			t.Errorf("then %d writes failed and %d left no room", failed, noRoom)
		}
		if used, _, err := files.FileUsage(); err != nil || used != 10 {
			t.Errorf("%d bytes of files are left, want the stuck 10: %v", used, err)
		}
	})
}

// Somebody can open the file between the look at the list and its turn.
func TestRetrySparesReopenedFile(t *testing.T) {
	for _, kind := range []string{"blob", "partial"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			seg, files, ns := sweepCache(t, 1000, "lru", func() time.Time { return now })
			ref, path := sweepFile(t, ns, kind, 20)
			restore := blockUnlink(t, path)
			if err := seg.Put("large", 0, make([]byte, 1000)); !errors.Is(err, segcache.ErrPoolFull) {
				t.Fatal(err)
			}
			restore()
			now = now.Add(time.Minute)
			pass := evictionPass{cache: files}
			list, err := pass.fileCandidates()
			if err != nil || len(list) != 1 || list[0].FailedAt.IsZero() {
				t.Fatalf("%d files to try: %v", len(list), err)
			}
			if kind == "partial" {
				p, err := ns.OpenPartial(t.Context(), "first")
				if err != nil {
					t.Fatal(err)
				}
				p.Close()
			} else {
				r, err := ns.Open(ref)
				if err != nil {
					t.Fatal(err)
				}
				r.Close()
			}
			if size, err := list[0].Evict(); size != 0 || err != nil || len(pass.pending) != 0 {
				t.Errorf("chose the reopened file: %d bytes, %v", size, err)
			}
		})
	}
}

// In a directory where nothing can be deleted a write gives up after a few
// files, and the next one goes on with the others.
func TestWriteStopsAfterManyStuckFiles(t *testing.T) {
	now := time.Now()
	seg, files, ns := sweepCache(t, 1000, "lru", func() time.Time { return now })
	for i := range 20 {
		ref, err := ns.Put(t.Context(), fmt.Sprint(i), bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 50)), 50)
		if err != nil {
			t.Fatal(err)
		}
		hash, _ := ref.Hash()
		blockUnlink(t, ns.blobPath(hash))
	}
	for i, want := range []int{11, 2, 0, 0} {
		err := seg.Put("film", 0, make([]byte, 10))
		var pathErr *os.PathError
		if gaveUp := i < 2; gaveUp && !errors.As(err, &pathErr) || !gaveUp && !errors.Is(err, segcache.ErrPoolFull) {
			t.Errorf("write %d: %v", i+1, err)
		}
		pass := evictionPass{cache: files}
		if list, err := pass.fileCandidates(); err != nil || len(list) != want {
			t.Errorf("%d files left to try, want %d: %v", len(list), want, err)
		}
	}
}

// A lower budget retries even a recent failure. Normal writes and reserve trims wait.
func TestFailedUnlinkLowerBudget(t *testing.T) {
	for _, kind := range []string{"blob", "partial"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now()
			seg, files, ns := sweepCache(t, 1000, "lru", func() time.Time { return now })
			_, path := sweepFile(t, ns, kind, 300)
			restore := blockUnlink(t, path)
			if err := seg.Put("large", 0, make([]byte, 1000)); err == nil {
				t.Fatal("admitted a segment despite a stuck file")
			}
			restore()
			if _, err := ns.Put(t.Context(), "next", bytes.NewReader(make([]byte, 800)), 800); !errors.Is(err, ErrQuotaFull) {
				t.Errorf("file write: %v, want full", err)
			}
			seg.SetDiskUsage(func() (int64, int64, error) { return 2000, 50, nil })
			if err := seg.TrimDiskSpace(false); !errors.Is(err, segcache.ErrPoolFull) {
				t.Errorf("disk reserve: %v, want full", err)
			}
			if used, _, err := files.FileUsage(); err != nil || used != 300 {
				t.Fatalf("after reserve trim: %d file bytes, want 300: %v", used, err)
			}
			seg.SetDiskUsage(nil)
			seg.SetBudget(250)
			if used, _, err := files.FileUsage(); err != nil || used != 0 {
				t.Fatalf("after budget trim: %d file bytes, want 0: %v", used, err)
			}
		})
	}
}

// A shared pool retries on the next admission, before or after a refresh.
// A local pool keeps the failure across reads and unrelated index writes.
func TestFailedUnlinkPoolScope(t *testing.T) {
	for _, pool := range []string{"shared", "local"} {
		for _, kind := range []string{"blob", "partial"} {
			t.Run(pool+"/"+kind, func(t *testing.T) {
				shared := pool == "shared"
				files, err := Open(t.TempDir(), Options{Unified: true, Shared: shared, SweepPeriod: -1, PoolCapacity: func() int64 { return 1 << 20 }})
				if err != nil {
					t.Fatal(err)
				}
				defer files.Close()
				ns := files.Namespace("games", Quota{})
				_, path := sweepFile(t, ns, kind, 300)
				var restore func()
				evict := func(_, _ int64, list segcache.FileCandidates) error {
					candidates, err := list()
					if err != nil {
						return err
					}
					if len(candidates) == 0 {
						return segcache.ErrPoolFull
					}
					_, err = candidates[0].Evict()
					if err == nil && restore == nil {
						// Block the deletion after the shared pool has measured the file.
						restore = blockUnlink(t, path)
					}
					return err
				}
				err = files.WithAllocation(t.Context(), evict)
				var pathErr *os.PathError
				if ends := shared && kind == "blob"; ends && !errors.As(err, &pathErr) || !ends && err != nil {
					t.Fatalf("first attempt: %v", err)
				}
				restore()
				// Inspect the next pass before WithAllocation can refresh its index.
				pass := evictionPass{cache: files}
				wantCandidates := 0
				if shared {
					wantCandidates = 1
				}
				if list, err := pass.fileCandidates(); err != nil || len(list) != wantCandidates {
					t.Errorf("before refresh: %d candidates, want %d, err %v", len(list), wantCandidates, err)
				}
				if _, err := ns.PutRetained(t.Context(), "other", bytes.NewReader([]byte{2}), 1); err != nil {
					t.Fatal(err)
				}
				ns.LookupKey("first")
				if _, err := files.Inventory(true); err != nil {
					t.Fatal(err)
				}
				err = files.WithAllocation(t.Context(), evict)
				if shared && err != nil || !shared && !errors.Is(err, segcache.ErrPoolFull) {
					t.Fatalf("second attempt: %v", err)
				}
				want := int64(301)
				if shared {
					want = 1
				}
				if used, _, err := files.FileUsage(); err != nil || used != want {
					t.Fatalf("after retry: used %d, want %d: %v", used, want, err)
				}
			})
		}
	}
}

func TestFailedUnlinkMinute(t *testing.T) {
	now := time.Now()
	seg, files, ns := sweepCache(t, 1000, "lru", func() time.Time { return now })
	_, path := sweepFile(t, ns, "blob", 300)
	restore := blockUnlink(t, path)
	write := func() error { return seg.Put("film", 0, make([]byte, 1000)) }
	if err := write(); !errors.Is(err, segcache.ErrPoolFull) {
		t.Fatal(err)
	}
	restore()
	now = now.Add(time.Minute - time.Nanosecond)
	if err := write(); !errors.Is(err, segcache.ErrPoolFull) {
		t.Fatalf("early retry: %v", err)
	}
	now = now.Add(time.Nanosecond)
	if err := write(); err != nil {
		t.Fatal(err)
	}
	if used, _, err := files.FileUsage(); err != nil || used != 0 {
		t.Fatalf("after retry: %d file bytes, want 0: %v", used, err)
	}
}

func TestMaintenanceWholeFilesAfterClose(t *testing.T) {
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocked=%t", failFirst), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const size = 10 << 20
				seg, files, ns := sweepCache(t, 3*size, "lru", time.Now)
				_, first := sweepFile(t, ns, "blob", size)
				time.Sleep(time.Second)
				ref, err := ns.Put(t.Context(), "second", bytes.NewReader(make([]byte, size)), size)
				if err != nil {
					t.Fatal(err)
				}
				hash, _ := ref.Hash()
				second := ns.blobPath(hash)
				resume := make(chan struct{})
				files.options.CheckVolume = func() error {
					// Hold finish outside the allocation lock before its first unlink.
					if len(ns.pendingBlobs) != 0 {
						<-resume
					}
					return nil
				}
				limit := int64(1)
				if failFirst {
					limit = size // the second file would need a fresh selection
					defer blockUnlink(t, first)()
				}
				go seg.SetBudget(limit)
				synctest.Wait()
				if !ns.pendingBlobs[filepath.Base(first)] {
					close(resume)
					t.Fatal("first file was not selected")
				}
				seg.SetFilePool(nil)
				files.Close()
				seg.Close()
				close(resume)
				synctest.Wait()
				if _, err := os.Stat(second); err != nil {
					t.Errorf("lost second file after shutdown (first blocked %t): %v", failFirst, err)
				}
				if _, err := os.Stat(first); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

func TestFailedUnlinkDuringDiskSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const mib = 1 << 20
		seg, _, ns := sweepCache(t, 200*mib, "lru", time.Now)
		_, blob := sweepFile(t, ns, "blob", 10*mib)
		blockUnlink(t, blob)
		time.Sleep(time.Second)
		piece := make([]byte, mib)
		for i := range 55 {
			if err := seg.Put("old", i, piece); err != nil {
				t.Fatal(err)
			}
		}
		paths, err := filepath.Glob(filepath.Join(seg.Directory(), "data", "*", "*", "*.seg"))
		if err != nil || len(paths) != 55 {
			t.Fatalf("found %d old pieces: %v", len(paths), err)
		}
		for _, path := range paths {
			blockUnlink(t, path)
		}

		// Both writers count the old pieces before either unlink fails.
		var pause chan struct{}
		var spent int64
		seg.SetDiskUsage(func() (int64, int64, error) {
			if gate := pause; gate != nil {
				pause = nil
				<-gate
			}
			return 1000 * mib, 50*mib - spent, nil
		})
		for i := range 10 {
			gate := make(chan struct{})
			pause = gate
			done := make(chan error, 1)
			go func() { done <- seg.Put("second", i, piece) }()
			synctest.Wait()
			if pause != nil {
				close(gate)
				t.Fatal("second writer did not reach the disk sample")
			}
			first := seg.Put("first", i, piece)
			close(gate)
			second := <-done
			synctest.Wait()
			if first == nil {
				t.Fatal("first writer spent the reserve")
			}
			if second == nil {
				spent += mib
				t.Errorf("pair %d: %d MiB below reserve", i+1, spent/mib)
			} else if !errors.Is(second, segcache.ErrPoolFull) {
				t.Fatalf("second writer: %v", second)
			}
		}
	})
}

func TestFailedUnlinkBeforeDiskSample(t *testing.T) {
	seg, _, _ := sweepCache(t, 1000, "lru", time.Now)
	if err := seg.Put("old", 0, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob(filepath.Join(seg.Directory(), "data", "*", "*", "*.seg"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("old piece: %v, %v", paths, err)
	}
	blockUnlink(t, paths[0])
	if err := seg.Remove("old"); err == nil {
		t.Fatal("expected the old piece to remain on disk")
	}
	// This fresh sample already excludes the failed unlink from free space.
	seg.SetDiskUsage(func() (int64, int64, error) { return 2000, 200, nil })
	if err := seg.Put("play", 0, make([]byte, 100)); err != nil {
		t.Fatalf("refused a fill with 100 bytes above reserve: %v", err)
	}
}

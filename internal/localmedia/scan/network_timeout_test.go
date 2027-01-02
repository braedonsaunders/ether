package scan

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// These tests run in synctest's time: a call that never returns costs no real
// time, and a slow machine can't make a healthy call look stuck.

// A network folder whose listing never returns must not stop the walk:
// the scan skips that folder, reports it, and emits the other files.
func TestNetworkReadDirThatNeverReturnsIsSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "A Film (2020)", "a.mkv"), "a")
		writeOld(t, filepath.Join(root, "Stuck (2021)", "s.mkv"), "s")
		writeOld(t, filepath.Join(root, "Z Film (2022)", "z.mkv"), "z")

		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		s.NetworkCallTimeout = 50 * time.Millisecond
		s.readDirFn = func(abs string) ([]os.DirEntry, error) {
			if filepath.Base(abs) == "Stuck (2021)" {
				<-stuck // a FUSE call that never answers
			}
			return os.ReadDir(abs)
		}

		done := make(chan struct{})
		var sum Summary
		var err error
		go func() {
			defer close(done)
			sum, err = s.ScanRoot(context.Background(), "r1")
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("scan did not finish: one stuck folder listing stopped the whole walk")
		}
		if err != nil {
			t.Fatal(err)
		}
		if sum.TimedOut != 1 || !sum.Incomplete {
			t.Fatalf("summary = TimedOut %d Incomplete %v, want 1 and true", sum.TimedOut, sum.Incomplete)
		}
		var got []string
		for _, c := range st.drain() {
			got = append(got, c.Entry.RelPath)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != "A Film (2020)/a.mkv,Z Film (2022)/z.mkv" {
			t.Fatalf("emitted %v, want the two folders that answered", got)
		}
	})
}

// A stuck directory stat on a network root is bounded the same way.
func TestNetworkDirStatThatNeverReturnsIsSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "Good", "g.mkv"), "g")
		writeOld(t, filepath.Join(root, "Stuck", "s.mkv"), "s")

		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		s.NetworkCallTimeout = 50 * time.Millisecond
		s.statDirFn = func(abs string) (os.FileInfo, error) {
			if filepath.Base(abs) == "Stuck" {
				<-stuck
			}
			return os.Stat(abs)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sum, err := s.ScanRoot(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		if sum.TimedOut != 1 {
			t.Fatalf("TimedOut = %d, want 1", sum.TimedOut)
		}
		changes := st.drain()
		if len(changes) != 1 || changes[0].Entry.RelPath != "Good/g.mkv" {
			t.Fatalf("changes = %+v, want only Good/g.mkv", changes)
		}
	})
}

// Local disks keep the unbounded behaviour: a slow listing is waited for.
func TestLocalReadDirIsNotBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "Slow", "s.mkv"), "s")
		st := newMemState()
		s := newScanner(st, root)
		s.NetworkCallTimeout = 10 * time.Millisecond
		s.readDirFn = func(abs string) ([]os.DirEntry, error) {
			if filepath.Base(abs) == "Slow" {
				time.Sleep(100 * time.Millisecond)
			}
			return os.ReadDir(abs)
		}
		sum, err := s.ScanRoot(context.Background(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		if sum.TimedOut != 0 || sum.Incomplete {
			t.Fatalf("local scan TimedOut %d Incomplete %v, want 0 and false", sum.TimedOut, sum.Incomplete)
		}
		if got := st.drain(); len(got) != 1 {
			t.Fatalf("changes = %d, want 1", len(got))
		}
	})
}

// On a network root the per-folder disc checks run in parallel, up to the
// device limit, instead of one folder at a time.
func TestNetworkChildFolderChecksRunInParallel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		const folders = 8
		for i := range folders {
			writeOld(t, filepath.Join(root, "Film "+string(rune('A'+i)), "f.mkv"), "x")
		}
		writeOld(t, filepath.Join(root, "Disc", "BDMV", "STREAM", "00000.m2ts"), "d")
		old := time.Now().Add(-time.Hour)
		for _, d := range []string{"Disc", "Disc/BDMV", "Disc/BDMV/STREAM"} {
			if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(d)), old, old); err != nil {
				t.Fatal(err)
			}
		}

		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		// No check may end before four have begun. One after the other they
		// would wait for each other until the limit.
		var mu sync.Mutex
		begun, four := 0, make(chan struct{})
		s.statDirFn = func(abs string) (os.FileInfo, error) {
			if b := filepath.Base(abs); b == "BDMV" || b == "VIDEO_TS" {
				mu.Lock()
				if begun++; begun == 4 {
					close(four)
				}
				mu.Unlock()
				<-four
			}
			return os.Stat(abs)
		}
		sum, err := s.ScanRoot(context.Background(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		if sum.TimedOut != 0 || sum.Incomplete {
			t.Fatalf("summary TimedOut %d Incomplete %v, want 0 and false", sum.TimedOut, sum.Incomplete)
		}
		var films, discs int
		for _, c := range st.drain() {
			if c.Entry.Kind == Disc {
				discs++
			} else {
				films++
			}
		}
		for _, e := range sum.Pending {
			if e.RelPath == "Disc" {
				discs++ // a new disc folder may still be settling; both mean it was found
			}
		}
		if films != folders || discs != 1 {
			t.Fatalf("emitted %d films and %d discs, want %d and 1", films, discs, folders)
		}
	})
}

// A network subfolder whose disc check never returns is skipped, not waited for.
func TestNetworkChildFolderCheckThatNeverReturnsIsSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "Good", "g.mkv"), "g")
		writeOld(t, filepath.Join(root, "Stuck", "s.mkv"), "s")
		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		s.NetworkCallTimeout = 50 * time.Millisecond
		s.statDirFn = func(abs string) (os.FileInfo, error) {
			if abs == filepath.Join(root, "Stuck", "BDMV") {
				<-stuck
			}
			return os.Stat(abs)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sum, err := s.ScanRoot(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		if sum.TimedOut != 1 {
			t.Fatalf("TimedOut = %d, want 1", sum.TimedOut)
		}
		changes := st.drain()
		if len(changes) != 1 || changes[0].Entry.RelPath != "Good/g.mkv" {
			t.Fatalf("changes = %+v, want only Good/g.mkv", changes)
		}
	})
}

// A mount where more folders are stuck than the device has I/O slots must
// not wedge: this scan and the next one on the same Scanner both finish.
func TestNetworkStuckMountDoesNotWedgeLaterScans(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		for i := range 6 {
			writeOld(t, filepath.Join(root, "Stuck "+string(rune('A'+i)), "s.mkv"), "s")
		}
		writeOld(t, filepath.Join(root, "top.mkv"), "t")
		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		s.NetworkCallTimeout = 50 * time.Millisecond
		var calls atomic.Int32
		s.statDirFn = func(abs string) (os.FileInfo, error) {
			calls.Add(1)
			if strings.HasPrefix(filepath.Base(filepath.Dir(abs)), "Stuck ") || strings.HasPrefix(filepath.Base(abs), "Stuck ") {
				<-stuck
			}
			return os.Stat(abs)
		}
		type result struct {
			sum Summary
			err error
		}
		for scan := 1; scan <= 3; scan++ {
			limit := 10 * time.Second
			if scan == 3 {
				// Every slot is now held by an abandoned call. A long timeout
				// must not make each later scan wait it out for a slot.
				s.NetworkCallTimeout = time.Minute
				limit = 2 * time.Second
			}
			calls.Store(0)
			done := make(chan result, 1)
			go func() {
				sum, err := s.ScanRoot(context.Background(), "r1")
				done <- result{sum, err}
			}()
			select {
			case r := <-done:
				if r.err != nil {
					t.Fatalf("scan %d: %v", scan, r.err)
				}
				if !r.sum.Incomplete || r.sum.TimedOut == 0 {
					t.Fatalf("scan %d: Incomplete %v TimedOut %d, want true and > 0", scan, r.sum.Incomplete, r.sum.TimedOut)
				}
			case <-time.After(limit):
				t.Fatalf("scan %d hung: abandoned calls wedged the device's I/O slots", scan)
			}
			if n := calls.Load(); scan == 3 && n != 1 {
				t.Fatalf("scan 3 began %d calls, want only the look at the root", n)
			}
		}
	})
}

// A mount that is stuck before the scan begins makes the root offline. The next
// scan does not start another call there, and one after the answer reads it all.
func TestStuckRootIsOfflineUntilItAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "Film", "f.mkv"), "f")
		st := newMemState()
		s := newScanner(st, root)
		s.NetworkCallTimeout = time.Minute
		stuck := make(chan struct{})
		var calls atomic.Int32
		s.statDirFn = func(abs string) (os.FileInfo, error) {
			calls.Add(1)
			<-stuck
			return os.Stat(abs)
		}
		scan := func(wait time.Duration) Summary {
			t.Helper()
			start := time.Now()
			sum, err := s.ScanRoot(t.Context(), "r1")
			if err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != wait {
				t.Fatalf("the scan waited %v, want %v", got, wait)
			}
			return sum
		}
		for i, wait := range []time.Duration{time.Minute, 0} {
			if sum := scan(wait); sum.Status.Online || sum.Status.Reason != unverifiedRoot {
				t.Fatalf("scan %d: status %+v, want offline", i+1, sum.Status)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("%d calls to the stuck root, want 1", n)
		}
		time.Sleep(stuckRetry)
		scan(time.Minute)
		if n := calls.Load(); n != 2 {
			t.Fatalf("%d calls an hour later, want one more", n)
		}
		close(stuck)
		synctest.Wait()
		if sum := scan(0); !sum.Status.Online || len(st.drain()) != 1 {
			t.Fatalf("after the answer: %+v, want the film", sum)
		}
	})
}

// Without its ignore file a folder's ignored films would come in.
func TestNetworkIgnoreFileThatNeverReturnsSkipsTheFolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		writeOld(t, filepath.Join(root, "Good", "g.mkv"), "g")
		writeOld(t, filepath.Join(root, "Stuck", "s.mkv"), "s")
		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		s.openIgnoreFn = func(abs string) (*os.File, error) {
			if filepath.Base(filepath.Dir(abs)) == "Stuck" {
				<-stuck
			}
			return os.Open(abs)
		}
		sum, err := s.ScanRoot(t.Context(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		changes := st.drain()
		if sum.TimedOut != 1 || !sum.Incomplete || len(changes) != 1 || changes[0].Entry.RelPath != "Good/g.mkv" {
			t.Fatalf("TimedOut %d Incomplete %v changes %+v, want only Good/g.mkv", sum.TimedOut, sum.Incomplete, changes)
		}
	})
}

// Whatever call is stuck, the end of the scan is returned at once and as such.
func TestNetworkScanEndsWhileACallIsStuck(t *testing.T) {
	for _, name := range []string{"root", "Film", "BDMV", "f.mkv"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "root")
				writeOld(t, filepath.Join(root, "Film", "f.mkv"), "f")
				stuck := make(chan struct{})
				t.Cleanup(func() { close(stuck) })
				st := newMemState()
				s := newScanner(st, root)
				s.classOverride = ClassNetwork
				s.NetworkCallTimeout = time.Minute
				s.statDirFn = func(abs string) (os.FileInfo, error) {
					if filepath.Base(abs) == name {
						<-stuck
					}
					return os.Stat(abs)
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				sum, err := s.ScanRoot(ctx, "r1")
				if !errors.Is(err, context.DeadlineExceeded) || sum.TimedOut != 0 || time.Since(start) != time.Second {
					t.Fatalf("%v after %v with TimedOut %d, want the end of the scan after 1s", err, time.Since(start), sum.TimedOut)
				}
			})
		})
	}
}

// A file is gone from its folder, but the root doesn't answer whether it is still
// the same mount: nothing is told as missing, and the next scan looks again.
func TestNetworkMissingNeedsAnAnswerFromTheRoot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		gone := filepath.Join(root, "Film", "f.mkv")
		writeOld(t, gone, "f")
		writeOld(t, filepath.Join(root, "Film", "g.mkv"), "g")
		st := newMemState()
		s := newScanner(st, root)
		s.classOverride = ClassNetwork
		if _, err := s.ScanRoot(t.Context(), "r1"); err != nil {
			t.Fatal(err)
		}
		st.drain()
		st.snapshotCount()
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
		// Two changes within one tick of the disk's clock leave the same time.
		if err := os.Chtimes(filepath.Dir(gone), testNow, testNow); err != nil {
			t.Fatal(err)
		}
		stuck := make(chan struct{})
		var looks atomic.Int32
		s.readDirFn = func(abs string) ([]os.DirEntry, error) {
			if filepath.Base(abs) == "Film" {
				s.statDirFn = func(abs string) (os.FileInfo, error) {
					if abs == root {
						looks.Add(1)
						<-stuck
					}
					return os.Stat(abs)
				}
			}
			return os.ReadDir(abs)
		}
		sum, err := s.ScanRoot(t.Context(), "r1")
		if err != nil {
			t.Fatal(err)
		}
		if changes := st.drain(); len(changes) != 0 || !sum.Incomplete || sum.TimedOut != 1 {
			t.Fatalf("changes %+v Incomplete %v TimedOut %d, want nothing missing", changes, sum.Incomplete, sum.TimedOut)
		}
		close(stuck)
		synctest.Wait()
		if looks.Load() == 0 {
			t.Fatal("the root was not looked at")
		}
		s.readDirFn, s.statDirFn = nil, nil
		if _, err := s.ScanRoot(t.Context(), "r1"); err != nil {
			t.Fatal(err)
		}
		if changes := st.drain(); len(changes) != 1 || changes[0].Op != Missing || changes[0].Entry.RelPath != "Film/f.mkv" {
			t.Fatalf("changes %+v, want the film missing", changes)
		}
	})
}

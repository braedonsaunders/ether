package segcache

import (
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
)

// holdRenames starts n writes of a release whose renames don't end until release is
// called, and returns once the disk is full of them.
func holdRenames(t *testing.T, c *Cache, id string, n int) (release func()) {
	t.Helper()
	held, let := make(chan struct{}, n), make(chan struct{})
	c.beforeRename = func(string) {
		held <- struct{}{}
		<-let
	}
	errs := make(chan error, n)
	for i := range n {
		go func() { errs <- c.Put(id, 10000+i, make([]byte, 100)) }()
	}
	for range maxWriters {
		<-held
	}
	// The others wait without a file of their own, and so without a thread in the disk.
	if tmp, _ := filepath.Glob(filepath.Join(c.dataDir, "*", "*", "*.seg.*"+tmpExt)); len(tmp) != maxWriters {
		t.Errorf("%d pieces are on their way to the disk, want %d", len(tmp), maxWriters)
	}
	return func() {
		close(let)
		for range n {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	}
}

// A question for one piece never waits for the disk's work on others. Each question
// here would not end.
func TestReadersDoNotWaitForOtherPiecesOnTheirWayToTheDisk(t *testing.T) {
	c := openT(t, t.TempDir(), 0)
	const stored = 300
	for i := range stored {
		mustPut(t, c, "film", i, []byte("piece"))
	}
	release := holdRenames(t, c, "film", 180)
	for i := range stored {
		if b, ok := c.Get("film", i); !ok || string(b) != "piece" {
			t.Fatalf("stored piece %d: %q %v", i, b, ok)
		}
		if c.Has("film", stored+i) {
			t.Fatalf("piece %d was never stored", stored+i)
		}
	}
	for i := range 180 {
		if c.Has("film", 10000+i) {
			t.Fatal("a piece is there before its file is")
		}
	}
	release()
	for i := range 180 {
		if !c.Has("film", 10000+i) {
			t.Fatalf("piece %d got lost", 10000+i)
		}
	}
	if n := len(c.segmentLocks.held) + len(c.ownerLocks.held); n != 0 {
		t.Errorf("%d locks are kept for nothing", n)
	}
}

// Clearing one release waits for its writes. A play of another begins meanwhile.
func TestClearingAReleaseHoldsUpNoOther(t *testing.T) {
	c := openT(t, t.TempDir(), 0)
	mustPut(t, c, "film", 0, make([]byte, 100))
	release := holdRenames(t, c, "film", 180)
	cleared := make(chan error, 1)
	go func() { cleared <- c.ClearUnpinned("film") }()
	for { // until the clearing waits: it is the lock's only other user
		c.ownerLocks.mu.Lock()
		waiting := c.ownerLocks.held["film"].users > maxWriters
		c.ownerLocks.mu.Unlock()
		if waiting {
			break
		}
	}
	if err := c.Pin("other", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-cleared:
		t.Fatalf("cleared (%v) while pieces were still being written", err)
	default:
	}
	release()
	if err := <-cleared; err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pins(), c.Unpin("other", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
}

func TestUnpinDoesNotWaitForSweep(t *testing.T) {
	for _, closing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			c := openT(t, t.TempDir(), 1000)
			resume := make(chan struct{})
			c.Protect(func() map[string]bool { <-resume; return nil })
			mustPut(t, c, "film", 0, make([]byte, 100))
			mustPut(t, c, "old", 0, make([]byte, 100))
			if err := c.Pin("film", livePlaybackPin); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			c.budget = 150
			c.mu.Unlock()
			done := make(chan error, 2)
			go func() {
				done <- errors.Join(c.Unpin("film", livePlaybackPin),
					c.Pin("film", livePlaybackPin), c.Pin("new", livePlaybackPin))
			}()
			synctest.Wait()
			select {
			case err := <-done:
				if err != nil || len(c.Pins()) != 2 {
					t.Errorf("pins during sweep: %v %v", c.Pins(), err)
				}
			default:
				t.Error("unpin is waiting for the sweep")
				close(resume)
				return
			}
			if closing {
				go func() { done <- c.Close() }()
				synctest.Wait()
			}
			close(resume)
			synctest.Wait()
			if closing {
				if err := <-done; err != nil {
					t.Error(err)
				}
			} else if used, _ := c.Usage(); used != 100 || !c.Has("film", 0) {
				t.Errorf("after sweep: %d bytes, pins %v", used, c.Pins())
			}
		})
	}
}

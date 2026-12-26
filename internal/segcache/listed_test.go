package segcache

import (
	"os"
	"testing"
)

// copyBehind puts a piece into the cache's folder without the cache: only a look
// on the disk finds it.
func copyBehind(t *testing.T, c *Cache, release string, from, to int) {
	t.Helper()
	b, err := os.ReadFile(segPath(c, release, from))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segPath(c, release, to), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAPieceThatIsNotStoredIsNotLookedForOnTheDisk(t *testing.T) {
	dir := t.TempDir()
	c := openT(t, dir, 0)
	mustPut(t, c, "new", 0, make([]byte, 100))
	copyBehind(t, c, "new", 0, 1)
	if c.Has("new", 1) {
		t.Error("the disk was asked about a piece of a film whose folder is new")
	}
	if _, ok := c.Get("new", 1); ok {
		t.Error("the disk was read for a piece that isn't stored")
	}
	mustPut(t, c, "old", 0, make([]byte, 100))
	mustPut(t, c, "old", 7, make([]byte, 100))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	// After a restart, before the count: the folder is listed for a player.
	c = openT(t, dir, 0)
	if !c.Has("old", 0) {
		t.Fatal("a stored piece was not found")
	}
	if err := c.Pin("old", livePlaybackPin); err != nil {
		t.Fatal(err)
	}
	if c.Has("old", 5) {
		t.Fatal("a piece that was never stored")
	}
	c.listers.Wait()
	copyBehind(t, c, "old", 0, 5)
	if c.Has("old", 5) {
		t.Error("the disk was asked after the folder had been listed")
	}
	if b, ok := c.Get("old", 7); !ok || len(b) != 100 {
		t.Error("a piece from the list can't be read")
	}
	if n := c.ReleaseBytes("old"); n != 200 {
		t.Errorf("%d bytes counted, want 200", n)
	}
}

// A file whose deletion failed is no longer in the index. Clearing the film takes it
// all the same.
func TestClearingAFilmTakesFilesTheIndexDoesNotKnow(t *testing.T) {
	c := openT(t, t.TempDir(), 0)
	mustPut(t, c, "film", 0, make([]byte, 100))
	copyBehind(t, c, "film", 0, 1)
	if c.Has("film", 1) {
		t.Fatal("the index knows the file")
	}
	if err := c.Remove("film"); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := os.Stat(segPath(c, "film", i)); !os.IsNotExist(err) {
			t.Errorf("piece %d is still on the disk (%v)", i, err)
		}
	}
}

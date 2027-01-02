package segcache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A file that could not be deleted is charged to the room only until it is in the
// index again, whichever way it gets there.
func TestRoomAfterFailedUnlink(t *testing.T) {
	const size = 100
	remove := func(t *testing.T, c *Cache) {
		if err := c.Remove("film"); err != nil {
			t.Fatal(err)
		}
	}
	for name, back := range map[string]struct {
		again func(*testing.T, *Cache)
		fails int
	}{
		"found again": {again: remove, fails: 1},
		"found by a read": {again: func(t *testing.T, c *Cache) {
			c.indexed.Store(false) // until then a read looks on the disk
			_, ok := c.Get("film", 0)
			if c.indexed.Store(true); !ok {
				t.Fatal("not found")
			}
			remove(t, c)
		}, fails: 1},
		"written again, longer": {again: func(t *testing.T, c *Cache) {
			mustPut(t, c, "film", 0, make([]byte, 3*size))
			remove(t, c)
		}, fails: 1},
		"written again, shorter": {again: func(t *testing.T, c *Cache) {
			mustPut(t, c, "film", 0, make([]byte, size/4))
			remove(t, c)
		}, fails: 1},
		"found damaged": {again: func(t *testing.T, c *Cache) {
			if err := os.Truncate(segPath(c, "film", 0), 3); err != nil {
				t.Fatal(err)
			}
			remove(t, c)
		}, fails: 1},
		"twice": {again: remove, fails: 2},
	} {
		t.Run(name, func(t *testing.T) {
			c := openT(t, t.TempDir(), 1000)
			if err := c.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			empty := c.AdmissibleRoom()
			path := segPath(c, "film", 0)
			blocked := filepath.Join(path, "x")
			for range back.fails {
				mustPut(t, c, "film", 0, make([]byte, size))
				full := c.AdmissibleRoom()
				// A folder with something in it can't be deleted like a file.
				if err := errors.Join(os.Rename(path, path+".saved"), os.MkdirAll(blocked, 0o755)); err != nil {
					t.Fatal(err)
				}
				if err := c.Remove("film"); err == nil {
					t.Fatal("no failure")
				}
				if err := errors.Join(os.Remove(blocked), os.Remove(path), os.Rename(path+".saved", path)); err != nil {
					t.Fatal(err)
				}
				if room := c.AdmissibleRoom(); room != full || room >= empty {
					t.Errorf("room %d with the file still there, want %d", room, full)
				}
			}
			back.again(t, c)
			if _, n := diskUsage(t, c); n != 0 || c.used != 0 {
				t.Fatalf("%d files, %d bytes in the index", n, c.used)
			}
			if room := c.AdmissibleRoom(); room != empty || len(c.stuck) != 0 {
				t.Errorf("room %d in the empty cache, want %d; %v", room, empty, c.stuck)
			}
		})
	}
}

// Two pieces of one place that wait to be deleted are one file on the disk.
func TestRoomAfterTwoDeletionsOfOneFile(t *testing.T) {
	for _, order := range []string{"both failed", "gone", "reverse"} {
		c := openT(t, t.TempDir(), 1000)
		if err := c.Account(t.Context()); err != nil {
			t.Fatal(err)
		}
		empty := c.AdmissibleRoom()
		mustPut(t, c, "film", 0, make([]byte, 100))
		c.mu.Lock()
		r := c.rels["film"]
		first := r.segs[0]
		c.dropLocked(first)
		c.insertLocked(r, 0, 70, 1)
		second := r.segs[0]
		c.dropLocked(second)
		if order == "reverse" {
			first, second = second, first
		}
		c.finishDroppedLocked(first, false)
		c.finishDroppedLocked(second, order == "gone")
		c.mu.Unlock()
		want := empty - 70
		if order == "gone" {
			want = empty
		}
		if room := c.AdmissibleRoom(); room != want {
			t.Errorf("%s: room %d, want %d", order, room, want)
		}
	}
}

func TestRoomAfterStuckFileDisappears(t *testing.T) {
	for _, what := range []string{"file", "directory", "still blocked", "read"} {
		t.Run(what, func(t *testing.T) {
			c := openT(t, t.TempDir(), 1000)
			if err := c.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := c.AdmissibleRoom()
			mustPut(t, c, "film", 0, make([]byte, 100))
			path := segPath(c, "film", 0)
			if err := errors.Join(os.Remove(path), os.MkdirAll(filepath.Join(path, "blocked"), 0o755)); err != nil {
				t.Fatal(err)
			}
			if err := c.Remove("film"); err == nil {
				t.Fatal("expected a failed deletion")
			}
			switch what {
			case "directory":
				path = filepath.Dir(path)
			case "still blocked":
				want -= 100
			}
			if what != "still blocked" {
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			}
			if what == "read" {
				c.indexed.Store(false)
				c.Get("film", 0)
				if err := c.Account(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if err := c.Remove("film"); err != nil {
				t.Fatal(err)
			}
			if got := c.AdmissibleRoom(); got != want {
				t.Errorf("room %d, want %d", got, want)
			}
		})
	}
}

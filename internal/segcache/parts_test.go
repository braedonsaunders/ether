package segcache

import (
	"math"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// Two files of one release lie in parts of their own. Each is counted by itself, and
// the release is protected, listed and dropped with both.
func TestFilesInPartsOfARelease(t *testing.T) {
	const size = 100
	// The last part and the last block a number can name.
	last := core.PartSegment(1<<20-1, 0)
	if far := core.PartSegment(1<<20-1, 1<<32-1); far <= last || float64(far) >= 1<<53 || core.SegmentPart(far) != 1<<20-1 {
		t.Fatalf("segment %d is not exact everywhere", far)
	}
	shared, _ := openSharedT(t, t.TempDir(), 0, "node")
	dir := t.TempDir()
	local := openT(t, dir, 0)
	fill := func(c *Cache) {
		c.RecordPlay("film", "Film", 5*size)
		for i := range 3 {
			mustPut(t, c, "film", i, payload("film", i, 0, size))
		}
		for i := range 4 {
			mustPut(t, c, "film", last+i, payload("film", last+i, 0, size))
		}
	}
	check := func(name string, c *Cache) {
		t.Helper()
		if all, first, second, none := c.ReleaseBytes("film"), c.PartBytes("film", 1), c.PartBytes("film", last+3), c.PartBytes("film", core.PartSegment(7, 0)); all != 7*size || first != 3*size || second != 4*size || none != 0 {
			t.Errorf("%s: %d bytes, %d and %d by part, %d in one with nothing", name, all, first, second, none)
		}
		// Seven blocks of five are no whole film.
		if s := c.ReleaseCacheStates(t.Context(), []string{"film"})["film"]; s.Bytes >= s.Size || s.Size != 5*size {
			t.Errorf("%s: state %+v", name, s)
		}
		d, ok := c.ReleaseDetail("film")
		if !ok || d.Segments != 4 || d.SpanCount != 1 || len(d.Spans) != 1 || d.Spans[0] != (SegmentSpan{0, 3}) || d.EstimatedTotal != 5 || len(d.Coverage) != 5 {
			t.Errorf("%s: detail %+v", name, d)
		}
		for _, seg := range []int{0, 2, last, last + 3} {
			if got, ok := c.Get("film", seg); !ok || string(got) != string(payload("film", seg, 0, size)) {
				t.Errorf("%s: block %d is not there", name, seg)
			}
		}
	}
	fill(local)
	check("local", local)
	fill(shared)
	check("shared", shared)

	// After a start: before the folder was counted, and after.
	if err := local.Close(); err != nil {
		t.Fatal(err)
	}
	local = openT(t, dir, 0)
	if s := local.ReleaseCacheStates(t.Context(), []string{"film"})["film"]; s.Bytes != 4*size {
		t.Errorf("not counted yet: %+v", s)
	}
	if err := local.indexDisk(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("started again", local)

	for name, c := range map[string]*Cache{"local": local, "shared": shared} {
		if err := c.Pin("film", "owner"); err != nil {
			t.Fatal(err)
		}
		c.SetBudget(size)
		c.Sweep()
		check(name+", pinned and far too large", c)
		if err := c.Unpin("film", "owner"); err != nil {
			t.Fatal(err)
		}
		c.SetBudget(math.MaxInt64)
	}
	// A block that is replaced is counted once, and dropping the release drops all.
	for name, c := range map[string]*Cache{"local": openT(t, t.TempDir(), 0), "shared": shared} {
		fill(c)
		fill(c)
		check(name+", stored twice", c)
		if err := c.ClearUnpinned("film"); err != nil {
			t.Fatal(err)
		}
		if n := c.ReleaseBytes("film") + c.PartBytes("film", 0) + c.PartBytes("film", last); n != 0 || c.Has("film", 0) || c.Has("film", last) {
			t.Errorf("%s: %d bytes are left", name, n)
		}
	}
}

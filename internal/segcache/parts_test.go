package segcache

import (
	"math"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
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
	// openCounted has looked at its folder. Until then a state is read from the disk, where
	// what a play says is written a moment later.
	openCounted := func(dir string) *Cache {
		c := openT(t, dir, 0)
		if err := c.indexDisk(t.Context()); err != nil {
			t.Fatal(err)
		}
		return c
	}
	shared, _ := openSharedT(t, t.TempDir(), 0, "node")
	dir := t.TempDir()
	local := openCounted(dir)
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
	for name, c := range map[string]*Cache{"local": openCounted(t.TempDir()), "shared": shared} {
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

// How much a file has is asked at the start of a Play. In a shared cache that adds rows up
// only where a release has files in several parts, and finds them by the key.
func TestPartOfARelease(t *testing.T) {
	db := store.OpenTest(t)
	c, err := OpenShared(t.TempDir(), 0, db, "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	const size, said = 100, 12345 // what the release's row is made to say
	one, two := core.PartSegment(5, 0), core.PartSegment(9, 0)
	for _, tc := range []struct {
		name  string
		parts map[int]int // first block of a part: how many
		want  map[int]int64
		whole bool // for all that the state says
	}{
		{"an ordinary file", map[int]int{0: 3}, map[int]int64{0: said, one: 0}, true},
		{"a kept one", map[int]int{one: 3}, map[int]int64{one: said, 0: 0, two: 0}, true},
		{"both", map[int]int{0: 3, one: 2}, map[int]int64{0: 3 * size, one: 2 * size, two: 0}, false},
		{"two kept ones", map[int]int{one: 1, two: 2}, map[int]int64{one: size, two: 2 * size, 0: 0}, false},
		{"none", nil, map[int]int64{0: 0, one: 0}, false},
	} {
		c.RecordPlay(tc.name, "Film", said)
		for from, n := range tc.parts {
			for i := range n {
				mustPut(t, c, tc.name, from+i, payload(tc.name, i, 0, size))
			}
		}
		if len(tc.parts) > 0 {
			if _, err := db.ExecContext(t.Context(), `UPDATE segcache_releases SET bytes=? WHERE release_id=?`, said, tc.name); err != nil {
				t.Fatal(err)
			}
		}
		for seg, want := range tc.want {
			if got := c.PartBytes(tc.name, seg+1); got != want {
				t.Errorf("%s, part %d: %d bytes, want %d", tc.name, core.SegmentPart(seg), got, want)
			}
		}
		if s := c.ReleaseCacheStates(t.Context(), []string{tc.name})[tc.name]; (s.Bytes >= s.Size) != tc.whole || s.Size != said {
			t.Errorf("%s: state %+v", tc.name, s)
		}
	}

	explain := "EXPLAIN QUERY PLAN "
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if store.DialectOf(db) == store.Postgres {
		explain = "EXPLAIN "
		if _, err := tx.ExecContext(t.Context(), `SET LOCAL enable_seqscan = off`); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := tx.QueryContext(t.Context(), explain+partBytesSQL, "both", 0, "both", one, "both", "both", 0, one)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		into := make([]any, len(columns))
		for i := range into {
			into[i] = new(any)
		}
		into[len(into)-1] = &line
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil || plan.Len() == 0 || strings.Contains(plan.String(), "SCAN segcache") || strings.Contains(plan.String(), "Seq Scan") {
		t.Errorf("%v, not by the key:\n%s", err, plan.String())
	}
}

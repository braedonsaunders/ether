package segcache

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Reading for something nobody has asked for keeps nothing here longer.
func TestReadIndexedSegmentIsNoUse(t *testing.T) {
	c, err := Open(t.TempDir(), 1<<20, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	now := time.Now()
	c.now = func() time.Time { return now }
	for i, data := range []string{"one", "two"} {
		if err := c.Put("film", i, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.IndexedSegments("film"); got != 2 {
		t.Errorf("%d segments listed", got)
	}
	r := c.rels["film"]
	first, second := *r.segs[0], *r.segs[1]
	used, path := r.lastUsed, filepath.Join(r.dir, segName(0))
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	metrics := c.Metrics()
	if data, ok := c.ReadIndexedSegment("film", 0); !ok || string(data) != "one" {
		t.Fatalf("read %q, %v", data, ok)
	}
	if _, ok := c.ReadIndexedSegment("film", 5); ok {
		t.Error("read a segment that is not there")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if *r.segs[0] != first || *r.segs[1] != second || r.lastUsed != used || c.Metrics() != metrics || !after.ModTime().Equal(before.ModTime()) {
		t.Error("the read counts as use")
	}
	// A damaged file gives nothing and is left to an ordinary read.
	if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.ReadIndexedSegment("film", 0); ok || !c.HasIndexedSegment("film", 0) {
		t.Error("a damaged segment was read, or dropped")
	}
}

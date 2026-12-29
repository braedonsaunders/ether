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

func TestPreviewTaggedPieces(t *testing.T) {
	c := previewCacheT(t, false, 1<<20)
	watch(t, c, "film")
	tag := [8]byte{7}
	putPicture(t, c, "film", 1, tag[0])
	check := func(stage string, want bool) {
		t.Helper()
		if c.HasTaggedSegment("film", 1, tag, 10) != want || c.HasTaggedSegment("film", 1, [8]byte{8}, 10) || c.HasTaggedSegment("film", 1, tag, 11) {
			t.Errorf("%s: wrong file or size", stage)
		}
	}
	check("preview", true)
	if !c.PromotePreview("film", 1, tag) {
		t.Fatal("promotion")
	}
	check("promoted", true)
	fallback := &Cache{shared: &sharedCache{fallback: c}}
	if !fallback.HasTaggedSegment("film", 1, tag, 10) {
		t.Fatal("ignored local fallback")
	}
	fallback.shared.ready.Store(true)
	if fallback.HasTaggedSegment("film", 1, tag, 10) {
		t.Fatal("used inactive fallback")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c = openT(t, c.dir, 1<<20)
	if err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("scan", false)
	if _, ok := c.Get("film", 1); !ok {
		t.Fatal("read")
	}
	check("verified", true)
	if err := c.Put("film", 1, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	check("replaced", false)
}

// The preview key groups writes for accounting. Only the bytes written
// to disk can identify the file for the playback reserve.
func TestPreviewTagFromHead(t *testing.T) {
	c := previewCacheT(t, false, 1<<20)
	watch(t, c, "film")
	key, head := [8]byte{1}, [8]byte{2}
	for seg, prefix := range [][]byte{nil, head[:7], head[:]} {
		if err := c.PutPreviewParts(t.Context(), "film", seg, key, prefix, []byte{3}); err != nil {
			t.Fatal(err)
		}
		size := int64(len(prefix) + 1)
		if c.HasTaggedSegment("film", seg, key, size) || c.HasTaggedSegment("film", seg, head, size) != (len(prefix) == len(head)) {
			t.Errorf("wrong tag for %d-byte prefix", len(prefix))
		}
	}
}

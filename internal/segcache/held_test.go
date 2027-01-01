package segcache

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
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

func TestCheckPreviewSegment(t *testing.T) {
	tag := [8]byte{1}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"peek", nil}, {"wrong tag", errors.ErrUnsupported},
		{"replaced", core.ErrPreviewBusy}, {"replaced wrong tag", core.ErrPreviewBusy}, {"replaced damaged", core.ErrPreviewBusy},
		{"closed", core.ErrPreviewFull}, {"pass through", core.ErrPreviewFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openT(t, t.TempDir(), 1<<20)
			if err := c.Put("film", 0, tag[:]); err != nil {
				t.Fatal(err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			c = openT(t, c.dir, 1<<20)
			if err := c.Account(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := tag
			switch tc.name {
			case "peek":
				if _, _, ok := c.Peek("film", 0, 1); !ok {
					t.Fatal("not on disk")
				}
			case "wrong tag", "replaced wrong tag":
				want[0]++
			case "closed":
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
			case "pass through":
				c.passThrough = true
			}
			read := func(path string, n int64) ([]byte, error) {
				if tc.want == core.ErrPreviewFull {
					t.Error("read while cache unavailable")
				}
				data, err := readSegment(path, n)
				if tc.want == core.ErrPreviewBusy {
					if err := c.Put("film", 0, want[:]); err != nil {
						t.Error(err)
					}
					if tc.name == "replaced damaged" {
						return nil, errCorrupt
					}
				}
				return data, err
			}
			if err := c.checkPreviewSegment("film", 0, want, 8, read); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if (tc.want == nil || tc.want == errors.ErrUnsupported) && !c.HasTaggedSegment("film", 0, tag, 8) {
				t.Error("verified tag missing")
			}
		})
	}
}

// A fill whose records name themselves gets a piece from before a restart, and from
// then on the index vouches for it. What it can't have keeps its place.
func TestReadPreviewSegment(t *testing.T) {
	c := openT(t, t.TempDir(), 1<<20)
	for seg, data := range []string{"a good record", "a damaged one", "short"} {
		if err := c.Put("film", seg, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(c.rels["film"].dir, segName(1))
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1]++
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	c = openT(t, c.dir, 1<<20)
	if err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	for seg, want := range []struct {
		data string
		err  error
	}{{"a good record", nil}, {"", errors.ErrUnsupported}, {"", errors.ErrUnsupported}, {"", nil}} {
		if c.HasIndexedSegment("film", seg) {
			t.Errorf("piece %d is known already", seg)
		}
		data, err := c.ReadPreviewSegment("film", seg)
		if string(data) != want.data || err != want.err {
			t.Errorf("piece %d: %q, %v", seg, data, err)
		}
		if known := c.HasIndexedSegment("film", seg); known != (want.data != "") {
			t.Errorf("piece %d is known: %v", seg, known)
		}
	}
	if n := c.IndexedSegments("film"); n != 3 {
		t.Errorf("%d pieces, want 3", n)
	}
	// The disk does not give it at the moment.
	good := filepath.Join(c.rels["film"].dir, segName(0))
	if err := os.Rename(good, good+".away"); err != nil {
		t.Fatal(err)
	}
	if data, err := c.ReadPreviewSegment("film", 0); data != nil || err != core.ErrPreviewBusy {
		t.Errorf("not readable: %q, %v", data, err)
	}
	if err := os.Rename(good+".away", good); err != nil {
		t.Fatal(err)
	}
	if data, err := c.ReadPreviewSegment("film", 0); string(data) != "a good record" || err != nil {
		t.Errorf("readable again: %q, %v", data, err)
	}
	c.mu.Lock()
	r := c.rels["film"]
	_, err = c.verifyLocked(r, r.segs[0], func(path string, n int64) ([]byte, error) {
		if err := c.Put("film", 0, []byte("the play's own")); err != nil { // it holds nothing up
			t.Error(err)
		}
		return nil, errors.New("gone")
	})
	c.mu.Unlock()
	if err != core.ErrPreviewBusy {
		t.Errorf("replaced meanwhile: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadPreviewSegment("film", 0); err != core.ErrPreviewFull {
		t.Errorf("closed: %v", err)
	}
}

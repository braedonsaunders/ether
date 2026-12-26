package segcache

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWriterDoesNotWaitForSlowIndex(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.indexMu.Lock()
	defer c.indexMu.Unlock()
	if err := c.MakeFileRoom(0, 0, 100, nil); err != nil {
		t.Fatal(err)
	}
}

func TestPutProceedsWithStartupIndexHeld(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	c.SetFilePool(&startupFilePool{})
	c.indexMu.Lock()
	defer c.indexMu.Unlock()

	for _, id := range []string{"first", "second"} {
		if err := c.Put(id, 0, make([]byte, 400)); err != nil {
			t.Fatal(err)
		}
		if !c.Has(id, 0) {
			t.Fatalf("missing segment for %s", id)
		}
	}
	if c.indexed.Load() {
		t.Fatal("startup index unexpectedly finished")
	}
}

func TestStartupAccountingReconcilesBudget(t *testing.T) {
	dir := t.TempDir()
	old := openT(t, dir, 0)
	mustPut(t, old, "pinned", 0, make([]byte, 600))
	mustPut(t, old, "idle", 0, make([]byte, 200))
	older := time.Unix(1, 0)
	if err := os.Chtimes(segPath(old, "idle", 0), older, older); err != nil {
		t.Fatal(err)
	}
	if err := old.Pin("pinned", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	c := openT(t, dir, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := &startupFilePool{}
	c.SetFilePool(pool)
	if err := c.Put("new", 0, make([]byte, 300)); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	pool.afterAllocation = cancel // Stop RunAccounting after the first trim.
	pool.mu.Unlock()
	c.RunAccounting(ctx)
	if !c.indexed.Load() {
		t.Fatal("startup indexing did not complete")
	}
	if used, _ := c.Usage(); used != 900 || c.Has("idle", 0) || !c.Has("pinned", 0) || !c.Has("new", 0) {
		t.Fatalf("startup should evict only the idle segment, leaving 900 bytes, got %d", used)
	}
	if err := c.MakeFileRoom(0, 0, 500, nil); !errors.Is(err, ErrPoolFull) {
		t.Fatalf("admission against reconciled pinned bytes returned %v", err)
	}
}

type startupFilePool struct {
	mu              sync.Mutex
	afterAllocation func()
}

func (p *startupFilePool) WithAllocation(_ context.Context, fn func(int64, int64, FileCandidates) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	err := fn(0, 0, nil)
	if p.afterAllocation != nil {
		p.afterAllocation()
	}
	return err
}

func (*startupFilePool) FileUsage() (int64, int64, error) { return 0, 0, nil }

// One folder that can't be read is left out. The rest is counted, and the count
// ends: the console said "reading" for good otherwise.
func TestStartupAccountingLeavesOutAnUnreadableFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("folder permissions don't keep this user out")
	}
	dir := t.TempDir()
	old := openT(t, dir, 0)
	mustPut(t, old, "hidden", 0, make([]byte, 600))
	mustPut(t, old, "readable", 0, make([]byte, 200))
	hidden := filepath.Dir(filepath.Dir(segPath(old, "hidden", 0)))
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if hidden == filepath.Dir(filepath.Dir(segPath(old, "readable", 0))) {
		t.Fatal("both releases are in one folder")
	}
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o700) })
	var log bytes.Buffer
	c, err := Open(dir, 0, slog.New(slog.NewTextHandler(&log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	if used, _ := c.Usage(); used != 200 || c.AccountingPending() {
		t.Fatalf("counted %d bytes, still reading %v", used, c.AccountingPending())
	}
	if !strings.Contains(log.String(), hidden) {
		t.Fatalf("the log doesn't name the folder: %s", log.String())
	}
	// Without the data folder itself nothing is known, and it is tried again.
	data := filepath.Dir(hidden)
	c2, err := Open(dir, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if err := os.Chmod(data, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
	if err := c2.Account(t.Context()); err == nil || !c2.AccountingPending() {
		t.Fatalf("without the data folder: %v, still reading %v", err, c2.AccountingPending())
	}
}

// On Windows the folder's list already holds size and time of each file. The count
// uses them and asks no file itself, unless one of the release was deleted since.
func TestCountUsesTheFolderList(t *testing.T) {
	c := openT(t, t.TempDir(), 0)
	mustPut(t, c, "film", 0, make([]byte, 100))
	info, err := os.Lstat(segPath(c, "film", 0))
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	r := c.rels["film"]
	listed := r.unlinkGeneration
	c.mu.Unlock()
	count := func() int {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(r.segs)
	}
	// Neither piece 1 nor piece 2 is on the disk: only the list names them.
	c.accountSegment(t.Context(), "film", 1, segPath(c, "film", 1), experience{}, info, listed)
	if count() != 2 {
		t.Fatal("the count asked for a file that the list had described")
	}
	c.mu.Lock()
	r.unlinkGeneration++
	c.mu.Unlock()
	c.accountSegment(t.Context(), "film", 2, segPath(c, "film", 2), experience{}, info, listed)
	if count() != 2 {
		t.Fatal("a file deleted since the list was counted")
	}
}

// The list of a folder is handed out in parts that were read from the disk together. A
// file deleted after that and before its turn is not counted, although the list, as
// Windows gives it, still tells its size.
func TestCountLeavesOutAFileDeletedAfterTheListWasRead(t *testing.T) {
	dir := t.TempDir()
	old := openT(t, dir, 0)
	const files = 100
	for i := range files {
		mustPut(t, old, "film", i, make([]byte, 100))
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	c := openT(t, dir, 0)
	asked := 0
	c.testListedInfo = func(fs.DirEntry) (fs.FileInfo, error) {
		if asked++; asked == 40 {
			// In the second part of the list, all files not yet counted go.
			c.mu.Lock()
			r := c.rels["film"]
			known := maps.Clone(r.segs)
			r.unlinkGeneration++
			c.mu.Unlock()
			for i := range files {
				if known[i] == nil {
					if err := os.Remove(segPath(c, "film", i)); err != nil {
						t.Error(err)
					}
				}
			}
		}
		return sizeOnly{}, nil
	}
	if err := c.indexDisk(t.Context()); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(filepath.Dir(segPath(c, "film", 0)))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := 0
	for _, de := range left {
		if _, ok := parseSegName(de.Name()); ok {
			onDisk++
		}
	}
	if used, _ := c.SegmentUsage(); onDisk == 0 || used != int64(onDisk*100) {
		t.Fatalf("counted %d bytes for %d files on the disk", used, onDisk)
	}
}

// sizeOnly is a folder entry's file as Windows lists it.
type sizeOnly struct{ fs.FileInfo }

func (sizeOnly) Size() int64        { return headerSize + 100 }
func (sizeOnly) Mode() fs.FileMode  { return 0o600 }
func (sizeOnly) ModTime() time.Time { return time.Unix(1, 0) }

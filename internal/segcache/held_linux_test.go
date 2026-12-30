//go:build linux

package segcache

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadIndexedSegmentStallLeavesWriterAndPlayerFree(t *testing.T) {
	c, err := Open(t.TempDir(), 1<<20, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Put("fixture", 0, []byte("before")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.rels["fixture"].dir, segName(0))
	spare := path + ".fixture"
	if err := os.Rename(path, spare); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	heldDone := make(chan struct{})
	go func() { defer close(heldDone); _, _ = c.ReadIndexedSegment("fixture", 0) }()
	pipe, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Open has paired with the speculative reader. Restore the path while
	// its open file continues to wait for bytes that never arrive.
	defer func() { _ = pipe.Close(); <-heldDone }()
	if err := os.Rename(spare, path); err != nil {
		t.Fatal(err)
	}

	put := make(chan error, 1)
	go func() { put <- c.Put("fixture", 0, []byte("after")) }()
	lock := c.segmentLock("fixture", 0)
	defer lock.done()
	deadline := time.Now().Add(3 * time.Second)
	for lock.lock.TryRLock() {
		lock.lock.RUnlock()
		if len(put) != 0 || time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
	got := make(chan string, 1)
	go func() { raw, _ := c.Get("fixture", 0); got <- string(raw) }()
	select {
	case data := <-got:
		if data != "before" && data != "after" {
			t.Errorf("player got %q while the speculative disk read stalled", data)
		}
	case <-time.After(3 * time.Second):
		t.Error("a writer queuing behind the speculative read blocked the player")
	}
	_ = pipe.Close()
	if err := <-put; err != nil {
		t.Fatal(err)
	}
}

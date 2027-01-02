package segcache

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestPreviewWakesDueSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := marginCacheT(t, false, 1000, 0)
		c.SetDiskUsage(func() (int64, int64, error) { return 2000, 1500, nil })
		synctest.Wait()
		before := c.evictReq.Load()
		whileRenaming(t, c, func() {
			c.mu.Lock()
			c.floorAtNs -= int64(floorStatEvery)
			c.mu.Unlock()
		})
		if err := putPreview(c, "film", 0, 10); err != nil || c.evictReq.Load() == before {
			t.Fatalf("no sweep for stale floor: %v", err)
		}
	})
}

func TestPreviewTemporaryDiskSpace(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	err := putPreviewThen(c, "film", 0, 10, func() {
		// The sample predates the temporary file. Eleven more bytes
		// would put the volume below its reserve.
		policy := roomPolicy{admission: true, disk: diskLimit{bytes: 20, valid: true}}
		if err := c.makeRoom(0, 0, 11, nil, policy); !errors.Is(err, ErrPoolFull) {
			t.Errorf("temporary file missing from disk admission: %v", err)
		}
		// A fresh measurement sees ten bytes free above the reserve.
		disk := func() (int64, int64, error) { return 1000, 60, nil }
		limit, err := c.measureFileRoom(disk, c.files, false)
		if err != nil || limit.bytes != 20 {
			t.Errorf("temporary file counted twice: %+v %v", limit, err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAccountRemovesOnlyAbandonedTemps(t *testing.T) {
	c := openT(t, t.TempDir(), 1000)
	mustPut(t, c, "film", 0, []byte("play"))
	stale, err := c.writeTemp(filepath.Dir(segPath(c, "film", 0)), 1, nil, []byte("partial"))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	active := openT(t, c.dir, 1000)
	active.beforeRename = func(string) {
		checkTempOwners(t, active, stale)
	}
	mustPut(t, active, "film", 2, []byte("other"))
}

func checkTempOwners(t *testing.T, c *Cache, stale string) {
	next := openT(t, c.dir, 1000)
	if err := next.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Error("abandoned file survived accounting")
	}
}

func TestPreviewKeptBytes(t *testing.T) {
	c := marginCacheT(t, false, 1000, 0)
	room := c.AdmissibleRoom()
	if err := putPreview(c, "film", 0, 10); err != nil {
		t.Fatal(err)
	}
	if c.KeptBytes("film") != 0 || c.KeptBytes("film", 0) != 0 || c.ReleaseBytes("film") != 10 || c.AdmissibleRoom() != room {
		t.Fatal("unused picture charged to playback")
	}
	if !c.PromotePreview("film", 0, [8]byte{1}) || c.KeptBytes("film") != 10 || c.AdmissibleRoom() != room-10 {
		t.Fatal("played picture missing")
	}
}

func TestPreviewReplacesStuckPiece(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	empty := c.AdmissibleRoom()
	mustPut(t, c, "film", 0, make([]byte, 100))
	c.mu.Lock()
	e := c.rels["film"].segs[0]
	c.dropLocked(e)
	c.finishDroppedLocked(e, false)
	c.mu.Unlock()
	if err := putPreview(c, "film", 0, 10); err != nil {
		t.Fatal(err)
	}
	if got := c.AdmissibleRoom(); got != empty {
		t.Errorf("room %d, want %d", got, empty)
	}
}

func TestPlaybackSkipsOnlyPieceBeingDiscarded(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	c.beforeRename = func(string) {
		c.beforeRename = nil
		setBudget(c, 400)
	}
	called := false
	c.beforeUnlink = func() {
		called = true
		st := c.segmentLock("film", 0)
		if !st.TryLock() {
			t.Fatal("picture cleanup holds the playback lock")
		}
		st.Unlock()
		if err := c.Put("film", 0, []byte("play")); !errors.Is(err, ErrPoolFull) {
			t.Errorf("write to retiring path: %v", err)
		}
		mustPut(t, c, "film", 1, []byte("other"))
	}
	if err := putPreview(c, "film", 0, 10); err == nil || !called {
		t.Fatalf("no rollback: %v", err)
	}
	noFile(t, c, "film", 0)
	mustPut(t, c, "film", 0, []byte("play"))
}

func TestPreviewCloseDuringDiscard(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 0)
		whileRenaming(t, c, func() { setBudget(c, 400) })
		var next *Cache
		done := make(chan error, 1)
		c.beforeUnlink = func() {
			go func() { done <- c.Close() }()
			synctest.Wait()
			if len(done) != 0 {
				next = openT(t, c.dir, 1000)
				mustPut(t, next, "film", 0, []byte("play"))
			}
		}
		if putPreview(c, "film", 0, 10) == nil {
			t.Fatal("accepted picture")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if next == nil {
			next = openT(t, c.dir, 1000)
			mustPut(t, next, "film", 0, []byte("play"))
		}
		if got, ok := next.Get("film", 0); !ok || string(got) != "play" {
			t.Fatalf("replacement lost: %q", got)
		}
	})
}

func TestPreviewLateLinkAfterRemove(t *testing.T) {
	writeModes(t, func(t *testing.T, pooled bool) {
		c := marginCacheT(t, pooled, 1000, 0)
		whileRenaming(t, c, func() {
			src := c.previewWrites[0].source
			// Leave the source intact through a failed attempt to revoke it.
			if err := errors.Join(os.Rename(src, src+".saved"), os.MkdirAll(src+"/x", 0o755)); err != nil {
				t.Fatal(err)
			}
			if err := c.Remove("film"); err != nil {
				t.Log(err)
			}
			if err := errors.Join(os.Remove(src+"/x"), os.Remove(src), os.Rename(src+".saved", src)); err != nil {
				t.Fatal(err)
			}
		})
		if putPreview(c, "film", 0, 10) == nil {
			t.Fatal("accepted removed picture")
		}
		noFile(t, c, "film", 0)
	})
}

func TestPreviewCancelledDuringDiskSample(t *testing.T) {
	c := marginCacheT(t, true, 1000, 0)
	c.beforeRename = func(string) {
		disk := func() (int64, int64, error) {
			defer c.barPreviews("film")()
			return 1000, 60, nil
		}
		limit, err := c.measureFileRoom(disk, c.files, false)
		if err != nil || limit.bytes != 10 {
			t.Errorf("ten bytes above reserve after cancellation, got %+v %v", limit, err)
		}
	}
	if putPreview(c, "film", 0, 10) == nil {
		t.Fatal("accepted cancelled picture")
	}
}

func TestPreviewDiscardAndRemove(t *testing.T) {
	for _, order := range []string{"remove-first", "picture-first", "stuck"} {
		t.Run(order, func(t *testing.T) {
			c := marginCacheT(t, true, 1000, 0)
			mustPut(t, c, "film", 0, make([]byte, 10))
			path := segPath(c, "film", 0)
			st := c.segmentLock("film", 0)
			st.Lock()
			c.mu.Lock()
			r := c.rels["film"]
			r.users++
			e := r.segs[0]
			c.dropLocked(e)
			switch order {
			case "stuck":
				c.finishDroppedLocked(e, false)
			case "picture-first":
				// Leave a linked file with no index entry, as before publication.
				c.finishDroppedLocked(e, true)
				c.beforeUnlink = func() {
					if err := c.Remove("film"); err != nil {
						t.Error(err)
					}
					if _, err := os.Stat(path); err != nil {
						t.Error("Remove took the picture's file", err)
					}
				}
			}
			p := &previewWrite{rel: r, size: e.size}
			err := c.discardPicture(st, p, path, false)
			st.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if order == "picture-first" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Error("discard left its own link")
				}
			} else if _, err := os.Stat(path); err != nil {
				t.Error("discard took the removal's file", err)
			}
			c.mu.Lock()
			if order == "remove-first" {
				c.finishDroppedLocked(e, false)
			}
			c.releaseUseLocked(r)
			c.mu.Unlock()
			if err := c.Remove("film"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

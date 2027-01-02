package transcode

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/segcache"
)

func TestPreviewReplacementChargesOldAndStagingFiles(t *testing.T) {
	store := NewThumbnails(ThumbOptions{CacheDir: t.TempDir(), MaxBytes: 800})
	defer store.Close()
	path := store.previewFile("fixture", false)
	original, err := MarshalBIF([]BIFFrame{{JPEG: bytes.Repeat([]byte{1}, 512)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writePreview(path, []BIFFrame{{JPEG: bytes.Repeat([]byte{2}, 512)}}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, original) {
		t.Fatal("the store replaced a preview without space for both copies")
	}
}

func testPreviewDisk(t *testing.T, limit int64) *PreviewDisk {
	t.Helper()
	disk := NewPreviewDisk(t.TempDir(), limit, 0)
	disk.usage = func(string) (int64, int64, error) { return 1 << 30, 1 << 30, nil }
	return disk
}

func TestPreviewDiskShrinkDuringStagingWrite(t *testing.T) {
	disk := testPreviewDisk(t, 2048)
	path := filepath.Join(disk.dir, "new.bif")
	ready, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var writeErr error
	t.Cleanup(func() {
		select {
		case <-resume:
		default:
			close(resume)
		}
		<-finished
	})
	go func() {
		defer close(finished)
		_, writeErr = disk.store(t.Context(), path, 1024, nil, func(w io.Writer) error {
			if _, err := w.Write(make([]byte, 256)); err != nil {
				return err
			}
			close(ready)
			<-resume
			if n, err := w.Write(make([]byte, 768)); n != 0 || err != errPreviewDiskFull {
				t.Errorf("a stage grew after the budget shrank: %d bytes, %v", n, err)
				return err
			}
			return errPreviewDiskFull
		})
	}()
	select {
	case <-ready:
	case <-finished:
		t.Fatalf("staging writer did not start: %v", writeErr)
	}
	disk.SetBudget(128)
	disk.Trim()
	if disk.Budget() != 128 {
		t.Fatalf("disk limit = %d during staging, want 128", disk.Budget())
	}
	if _, err := disk.store(t.Context(), filepath.Join(disk.dir, "other.bif"), 64, nil, func(io.Writer) error {
		t.Error("another stage was admitted while an over-budget stage was open")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	close(resume)
	<-finished
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if files, err := os.ReadDir(disk.dir); err != nil || len(files) != 0 {
		t.Fatalf("a canceled stage left files: %v, %v", files, err)
	}
}

func TestPreviewDiskUndeletableFilesStillCount(t *testing.T) {
	for _, name := range []string{"old.bif", ".preview-old"} {
		t.Run(name, func(t *testing.T) {
			disk := testPreviewDisk(t, 800)
			old := filepath.Join(disk.dir, name)
			if err := os.WriteFile(old, make([]byte, 700), 0600); err != nil {
				t.Fatal(err)
			}
			disk.remove = func(path string) error {
				if path == old {
					return os.ErrPermission
				}
				return os.Remove(path)
			}
			disk.SetBudget(600)
			disk.Trim()
			path := filepath.Join(disk.dir, "new.bif")
			wrote := false
			write := func(w io.Writer) error {
				wrote = true
				_, err := w.Write(make([]byte, 200))
				return err
			}
			if _, err := disk.store(t.Context(), path, 200, nil, write); err != nil || wrote {
				t.Fatalf("an undeletable preview was credited as removed: wrote=%v, %v", wrote, err)
			}
			disk.remove = os.Remove
			if _, err := disk.store(t.Context(), path, 200, nil, write); err != nil || !wrote {
				t.Fatalf("write did not resume after cleanup became possible: wrote=%v, %v", wrote, err)
			}
			if _, err := os.Stat(old); !os.IsNotExist(err) {
				t.Fatalf("expired file still present: %v", err)
			}
		})
	}
}

func TestPreviewDiskDoesNotUnlinkAnOpenFile(t *testing.T) {
	disk := testPreviewDisk(t, 800)
	old := filepath.Join(disk.dir, "old.bif")
	if err := os.WriteFile(old, make([]byte, 700), 0600); err != nil {
		t.Fatal(err)
	}
	closeRead, ok := disk.beginRead(old)
	if !ok {
		t.Fatal("reader was refused")
	}
	path := filepath.Join(disk.dir, "new.bif")
	wrote := false
	write := func(w io.Writer) error {
		wrote = true
		_, err := w.Write(make([]byte, 200))
		return err
	}
	_, err := disk.store(t.Context(), path, 200, nil, write)
	closeRead()
	if err != nil || wrote {
		t.Fatalf("an open preview was credited as removed: wrote=%v, %v", wrote, err)
	}
	if _, err := disk.store(t.Context(), path, 200, nil, write); err != nil || !wrote {
		t.Fatalf("write did not resume after the reader left: wrote=%v, %v", wrote, err)
	}
}

func TestPreviewDiskLeavesTheDataVolumeReserve(t *testing.T) {
	disk := testPreviewDisk(t, 2048)
	const total, size = 1 << 30, 512
	reserve := segcache.MinFreeBytes(total)
	for _, row := range []struct {
		free int64
		want bool
	}{
		{0, false},
		{reserve, false},
		{reserve + size, false},
		{reserve + (64 << 20) + size - 1, false},
		{reserve + (64 << 20) + size, true},
	} {
		disk.usage = func(path string) (int64, int64, error) {
			if path != disk.dir {
				t.Errorf("disk reserve measured at %s instead of %s", path, disk.dir)
			}
			return total, row.free, nil
		}
		wrote := false
		_, err := disk.store(t.Context(), filepath.Join(disk.dir, "new.bif"), size, nil, func(w io.Writer) error {
			wrote = true
			_, err := w.Write(make([]byte, size))
			return err
		})
		if err != nil || wrote != row.want {
			t.Errorf("with %d bytes free: wrote=%v, err=%v, want write %v", row.free, wrote, err, row.want)
		}
	}
}

func TestPreviewDiskRetriesTrimWhenReaderReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := testPreviewDisk(t, 800)
		path := filepath.Join(disk.dir, "open.bif")
		if err := os.WriteFile(path, make([]byte, 700), 0600); err != nil {
			t.Fatal(err)
		}
		release, ok := disk.beginRead(path)
		if !ok {
			t.Fatal("reader was refused")
		}
		disk.SetBudget(600)
		disk.Trim()
		if _, err := os.Stat(path); err != nil {
			t.Errorf("trim unlinked an open preview: %v", err)
		}
		release()
		synctest.Wait()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("trim did not resume when the reader left: %v", err)
		}
	})
}

func TestPreviewDiskWaitsForRetriedTrim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := testPreviewDisk(t, 800)
		old := filepath.Join(disk.dir, "old.bif")
		if err := os.WriteFile(old, make([]byte, 700), 0600); err != nil {
			t.Fatal(err)
		}
		release, ok := disk.beginRead(old)
		if !ok {
			t.Fatal("reader was refused")
		}
		trimming, resume := make(chan struct{}), make(chan struct{})
		disk.remove = func(path string) error {
			if path == old {
				close(trimming)
				<-resume
			}
			return os.Remove(path)
		}
		disk.SetBudget(600)
		disk.Trim()
		release()
		<-trimming
		path := filepath.Join(disk.dir, "new.bif")
		done := make(chan error, 1)
		go func() {
			_, err := disk.store(t.Context(), path, 200, nil, func(w io.Writer) error {
				_, err := w.Write(make([]byte, 200))
				return err
			})
			done <- err
		}()
		synctest.Wait()
		select {
		case <-done:
			close(resume)
			t.Fatal("save returned before the trim released the disk")
		default:
			close(resume)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("requested preview was lost: %v", err)
		}
	})
}

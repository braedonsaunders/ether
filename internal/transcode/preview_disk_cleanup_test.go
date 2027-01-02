package transcode

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPreviewStartupRemovesOrphanedStagingFile(t *testing.T) {
	dir := t.TempDir()
	orphan := filepath.Join(dir, ".preview-orphan")
	other := filepath.Join(dir, "cached.bif")
	scratch := filepath.Join(dir, aheadPreviewScratch)
	if err := os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{orphan, other, filepath.Join(scratch, "packets.mkv")} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(1, 0)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	store := NewThumbnails(ThumbOptions{CacheDir: dir})
	defer store.Close()
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old staging file survived startup: %v", err)
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("abandoned ahead scratch survived startup: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("published cache file was removed: %v", err)
	}
}

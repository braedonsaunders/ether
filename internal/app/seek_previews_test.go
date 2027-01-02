package app

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/transcode"
)

func TestSeekPreviewCacheBudgetShares(t *testing.T) {
	const GiB = 1 << 30
	const cap = transcode.DefaultPreviewDiskBytes
	for _, row := range []struct {
		name, storage      string
		owner, media, disk int64
		previews, ahead    bool
		run                bool
	}{
		{"one GiB", "local", GiB, GiB - GiB/50, GiB / 50, true, true, true},
		{"ten GiB", "local", 10 * GiB, 10*GiB - 10*GiB/50, 10 * GiB / 50, true, true, true},
		{"capped", "local", 20 * GiB, 20*GiB - cap, cap, true, true, true},
		{"small", "local", 20 << 20, 20 << 20, cap, true, true, false},
		{"ahead off", "local", GiB, GiB, cap, true, false, false},
		{"all off", "local", GiB, GiB, cap, false, true, false},
		{"unlimited", "local", 0, 0, cap, true, true, true},
		{"shared", "shared", GiB, GiB, cap, true, true, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			settings := config.Transcode{SeekPreviews: row.previews, SeekPreviewsAhead: row.ahead}
			media, disk, spacing := seekPreviewCacheBudgets(config.Cache{BudgetBytes: row.owner, Storage: row.storage}, settings)
			wantSpacing := time.Duration(0)
			if row.run {
				wantSpacing = 10 * time.Second
			}
			if media != row.media || disk != row.disk || spacing != wantSpacing {
				t.Fatalf("media=%d previews=%d spacing=%v, want %d, %d and %v", media, disk, spacing, row.media, row.disk, wantSpacing)
			}
		})
	}
}

func TestSeekPreviewBudgetKeepsPinnedMedia(t *testing.T) {
	const MiB = 1 << 20
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.SeekPreviews = true
		c.Transcode.SeekPreviewsAhead = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cache, err := segcache.Open(filepath.Join(dir, "media"), 60*MiB, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	if err := cache.Pin("kept", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := cache.Put("kept", 0, make([]byte, 57*MiB)); err != nil {
		t.Fatal(err)
	}
	if err := cache.Put("ordinary", 0, make([]byte, 3*MiB)); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, cache: cache, previewDisk: transcode.NewPreviewDisk(filepath.Join(dir, "previews"), 0, 0)}
	for _, owner := range []int64{60 * MiB, 56 * MiB} {
		a.cacheBudgetMu.Lock()
		a.setCacheBudgets(config.Cache{BudgetBytes: owner, Storage: "local"})
		a.cacheBudgetMu.Unlock()
		used, media := cache.SegmentUsage()
		if preview := a.previewDisk.Budget(); media+preview != owner || preview != owner/50 {
			t.Fatalf("owner %d, media %d, previews %d", owner, media, preview)
		}
		if !cache.Has("kept", 0) || used != 57*MiB {
			t.Fatalf("kept media was lost or ordinary media was retained: %d bytes", used)
		}
	}
}

package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type hoverFixtureRunner []byte

func (hoverFixtureRunner) Start(transcode.Command) (transcode.Process, error) {
	return nil, core.ErrNotAvailable
}

func (r hoverFixtureRunner) Run(_ context.Context, cmd transcode.Command) error {
	_, err := cmd.Stdout.Write(r)
	return err
}

func TestRequestedPreviewsSurviveAheadSettings(t *testing.T) {
	const limit = 1 << 30
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	set := func(t *testing.T, previews, ahead bool, bytes int64) {
		t.Helper()
		if err := cfg.Update(func(c *config.Config) error {
			c.Transcode.SeekPreviews, c.Transcode.SeekPreviewsAhead = previews, ahead
			c.Cache.BudgetBytes = bytes
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	set(t, true, false, limit)
	cache, err := segcache.Open(filepath.Join(dir, "media"), limit, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewGray(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	bif, err := transcode.MarshalBIF([]transcode.BIFFrame{{JPEG: jpg.Bytes()}})
	if err != nil {
		t.Fatal(err)
	}
	previewDir := filepath.Join(dir, "seek-previews-v1")
	if err := os.MkdirAll(previewDir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := os.WriteFile(filepath.Join(previewDir, fmt.Sprintf("previous-%d.bif", i)), bif, 0600); err != nil {
			t.Fatal(err)
		}
	}

	boot := cfg.Read()
	boot.Cache = boot.EffectiveCache()
	disk := newSeekPreviewDisk(dir, boot)
	synctest.Test(t, func(t *testing.T) {
		store := transcode.NewThumbnails(transcode.ThumbOptions{
			FFmpeg: "fixture", OnDemand: true, PreviewDisk: disk, Runner: hoverFixtureRunner(jpg.Bytes()),
			PreviewInput: func(_ context.Context, input string) (string, func(), error) {
				return input, func() {}, nil
			},
			Ahead: transcode.PreviewAhead{Held: func(string) (func(time.Duration) bool, bool) { return nil, false }},
		})
		defer store.Close()
		a := &App{cfg: cfg, cache: cache, previewDisk: disk, previewThumbnails: store}
		check := func(label string, wantFiles int, wantMedia, wantDisk int64, wantAhead bool) {
			t.Helper()
			files, err := os.ReadDir(previewDir)
			if err != nil || len(files) != wantFiles {
				t.Errorf("%s: %d disk previews, want %d, error %v", label, len(files), wantFiles, err)
			}
			for i := range 5 {
				old, err := os.ReadFile(filepath.Join(previewDir, fmt.Sprintf("previous-%d.bif", i)))
				if err != nil || !bytes.Equal(old, bif) {
					t.Errorf("%s: previous preview %d changed: %v", label, i, err)
				}
			}
			if _, media := cache.SegmentUsage(); media != wantMedia || disk.Budget() != wantDisk {
				t.Errorf("%s: media=%d previews=%d, want %d and %d", label, media, disk.Budget(), wantMedia, wantDisk)
			}
			if got := store.TrickplayAhead(); got != wantAhead {
				t.Errorf("%s: previews ahead=%v, want %v", label, got, wantAhead)
			}
		}
		ask := func(key string) {
			store.RequestTrickplay(t.Context(), core.TrickplaySource{
				ReleaseID: key, InputURL: "/fixture.mkv", Info: core.MediaInfo{Duration: time.Minute},
				LocalLifetime: t.Context(), Request: &core.TrickplayRequest{Start: 10 * time.Second, Slots: 1, Pointed: true},
			})
			synctest.Wait()
		}
		apply := func(enabled, ahead bool, bytes int64) {
			set(t, enabled, ahead, bytes)
			a.cacheBudgetMu.Lock()
			defer a.cacheBudgetMu.Unlock()
			a.setCacheBudgets(cfg.Read().EffectiveCache())
		}
		const legacy = transcode.DefaultPreviewDiskBytes
		check("first start", 5, limit, legacy, false)
		ask("first-hover")
		check("first hover", 6, limit, legacy, false)
		apply(true, true, limit)
		check("ahead on", 6, limit-limit/50, limit/50, true)
		apply(true, false, limit)
		ask("next-hover")
		check("ahead off again", 7, limit, legacy, false)
		const small = 20 << 20
		apply(true, true, small)
		ask("small-limit-hover")
		check("small media limit", 8, small, legacy, false)
		apply(false, true, limit)
		ask("previews-disabled")
		check("all previews disabled", 8, limit, legacy, false)
	})
}

func TestAheadDoesNotSaveWhileMediaIsPinnedOverShare(t *testing.T) {
	const limit = 100 << 20
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	setAhead := func(enabled bool) {
		t.Helper()
		if err := cfg.Update(func(c *config.Config) error {
			c.Cache.BudgetBytes = limit
			c.Transcode.SeekPreviews = true
			c.Transcode.SeekPreviewsAhead = enabled
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setAhead(false)
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	playback := newTicketTestPlayback(t, "mkv")
	synctest.Test(t, func(t *testing.T) {
		cache, err := segcache.Open(filepath.Join(dir, "media"), limit, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()
		if err := cache.Account(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := cache.Pin("kept", "owner"); err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			if err := cache.Put("kept", i, make([]byte, limit/2)); err != nil {
				t.Fatal(err)
			}
		}

		c := cfg.Read()
		a := &App{cfg: cfg, cache: cache, playback: playback, previewDisk: newSeekPreviewDisk(dir, c)}
		ahead := a.previewsAhead(c)
		ahead.WatchPlayback = nil
		ahead.MayWork = func(*core.StreamInfo) bool { return true }
		ahead.HeldParts = func(string) int { return 1 }
		var moreHeld atomic.Bool
		ahead.Held = func(string) (func(time.Duration) bool, bool) {
			return func(at time.Duration) bool { return at == 0 || moreHeld.Load() && at == 20*time.Second }, false
		}
		input := func(_ context.Context, input string) (string, func(), error) {
			return input, func() {}, nil
		}
		ahead.HeldInput = func(ctx context.Context, name string, _ time.Duration) (string, func(), error) {
			return input(ctx, name)
		}
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{
			FFmpeg: "fixture", OnDemand: true, Runner: pictureRunner{frame.Bytes()},
			PreviewDisk: a.previewDisk, Ahead: ahead, PreviewInput: input,
		})
		defer thumbs.Close()
		a.previewThumbnails = thumbs
		setAhead(true)
		a.setCacheBudgets(cfg.Read().EffectiveCache())
		if used, budget := cache.SegmentUsage(); used != limit || budget != limit-limit/50 {
			t.Fatalf("media used %d of %d bytes after enabling previews ahead", used, budget)
		}
		src := core.TrickplaySource{ReleaseID: "ahead", InputURL: "http://127.0.0.1/fixture", Info: core.MediaInfo{
			Duration: time.Minute, KeyframesSource: core.KeyframeIndexMKVCues,
			Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 320, Height: 180}},
		}}
		thumbs.EnsureTrickplay(t.Context(), src)
		synctest.Wait()
		if sheet, ok := thumbs.TrickplaySheetSnapshot(src.ReleaseID, time.Minute, 0, 1); !ok || sheet.Fallback {
			t.Fatal("the ahead worker did not make the in-memory frame")
		}
		thumbs.LeaveTrickplayAhead(src.ReleaseID)
		synctest.Wait()
		previews := func() []string {
			t.Helper()
			files, err := filepath.Glob(filepath.Join(dir, "seek-previews-v1", "*.bif"))
			if err != nil {
				t.Fatal(err)
			}
			return files
		}
		if got := len(previews()); got != 0 {
			t.Errorf("%d ahead previews were saved while the media share was over budget", got)
		}
		src.Viewer = t.Context()
		src.Request = &core.TrickplayRequest{Start: 10 * time.Second, Slots: 1, Pointed: true}
		thumbs.RequestTrickplay(t.Context(), src)
		synctest.Wait()
		checkSlots := func(want ...time.Duration) {
			t.Helper()
			files := previews()
			if len(files) != 1 {
				t.Fatalf("%d files for the title, want 1", len(files))
			}
			data, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			bif, err := transcode.ParseBIF(data)
			if err != nil {
				t.Fatal(err)
			}
			slots := make([]time.Duration, bif.Len())
			for i := range slots {
				slots[i] = bif.Time(i)
			}
			if !slices.Equal(slots, want) {
				t.Errorf("saved %v for the same title, want %v", slots, want)
			}
		}
		checkSlots(10 * time.Second)
		if err := cache.Unpin("kept", "owner"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait() // Unpin schedules eviction on the cache worker.
		if used, budget := cache.SegmentUsage(); used > budget {
			t.Fatalf("media stayed over budget after unpinning: %d of %d bytes", used, budget)
		}
		moreHeld.Store(true)
		src.Viewer, src.Request = nil, nil
		thumbs.EnsureTrickplay(t.Context(), src)
		synctest.Wait()
		thumbs.LeaveTrickplayAhead(src.ReleaseID)
		synctest.Wait()
		checkSlots(0, 10*time.Second, 20*time.Second)
		src.Viewer = t.Context()
		src.Request = &core.TrickplayRequest{Start: 30 * time.Second, Slots: 1, Pointed: true}
		thumbs.RequestTrickplay(t.Context(), src)
		synctest.Wait()
		checkSlots(0, 10*time.Second, 20*time.Second, 30*time.Second)
	})
}

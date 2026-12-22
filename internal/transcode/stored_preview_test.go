package transcode

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStoredPreviewReplacesExtraction(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	var frames []BIFFrame
	for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
		frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
	}
	full, err := MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		file   []byte
		remote bool
		stored bool
	}{
		"complete":      {file: full, stored: true},
		"missing":       {},
		"damaged":       {file: full[:80]},
		"remote source": {file: full, remote: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index-sd.bif")
			if tc.file != nil {
				if err := os.WriteFile(path, tc.file, 0600); err != nil {
					t.Fatal(err)
				}
			}
			runner := &previewBatchRunner{}
			cache := t.TempDir()
			store := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: "ffmpeg", CacheDir: cache, OnDemand: true,
				PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
				StoredPreview: func(string) string { return path }})
			t.Cleanup(func() { _ = store.Close() })
			src := core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video",
				Info: core.MediaInfo{Duration: 2 * time.Minute}, LocalLifetime: context.Background()}
			if tc.remote {
				src.LocalLifetime = nil
			}
			data, ok := store.StoredTrickplayBIF(src)
			if ok != tc.stored || ok && !bytes.Equal(data, full) {
				t.Fatalf("stored index = %d bytes, %t", len(data), ok)
			}
			src.Request = &core.TrickplayRequest{Coarse: true}
			store.RequestTrickplay(context.Background(), src)
			store.wg.Wait()
			if extracted := len(runner.commands) > 0; extracted == tc.stored {
				t.Fatalf("extraction ran = %t", extracted)
			}
			if !tc.stored {
				return
			}
			// A coarse request also makes the 10-second frames available.
			state, _ := store.TrickplayState("key", src.Info.Duration)
			snap, _ := store.TrickplaySheetSnapshot("key", src.Info.Duration, 0, 12)
			if state.CoverageUntil != src.Info.Duration || snap.Fallback {
				t.Fatalf("coverage %s, fallback %t", state.CoverageUntil, snap.Fallback)
			}
			// The original file stays the only copy.
			if saved, _ := os.ReadDir(cache); len(saved) != 0 {
				t.Fatalf("stored preview was copied to the cache: %v", saved)
			}
		})
	}
}

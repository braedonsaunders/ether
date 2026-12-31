package transcode

import (
	"bytes"
	"context"
	"errors"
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
		folder bool // read from somewhere else, but a file of the owner's
	}{
		"complete":        {file: full, stored: true},
		"from an address": {file: full, remote: true, folder: true, stored: true},
		"missing":         {},
		"damaged":         {file: full[:80]},
		"remote source":   {file: full, remote: true},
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
			if tc.folder {
				src.StoredLifetime = context.Background()
			}
			if got := store.StoredTrickplayIndex(src); (got == path) != tc.stored || !tc.stored && got != "" {
				t.Fatalf("stored index = %q", got)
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

// Other programs choose their own interval. Every slot of Ether's gets the
// frame shown there, and frames between slots take no memory.
func TestStoredPreviewIntervals(t *testing.T) {
	const duration = 2 * time.Minute
	for _, interval := range []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 7 * time.Second, 10 * time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			var frames []BIFFrame
			for at := time.Duration(0); at < duration; at += interval {
				var frame bytes.Buffer
				img := image.NewRGBA(image.Rect(0, 0, 16, 16+int(at/time.Second))) // the height tells the time
				if err := jpeg.Encode(&frame, img, nil); err != nil {
					t.Fatal(err)
				}
				frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
			}
			raw, err := MarshalBIF(frames)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "index-sd.bif")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			runner := &previewBatchRunner{}
			store := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: "ffmpeg", OnDemand: true,
				PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
				StoredPreview: func(string) string { return path }})
			t.Cleanup(func() { _ = store.Close() })
			store.RequestTrickplay(t.Context(), core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video",
				Info: core.MediaInfo{Duration: duration}, LocalLifetime: t.Context(), Request: &core.TrickplayRequest{Coarse: true}})
			store.wg.Wait()
			if len(runner.commands) != 0 || store.frameCount("key") != 12 {
				t.Fatalf("%d extractions, %d frames kept, want 0 and 12", len(runner.commands), store.frameCount("key"))
			}
			for slot := time.Duration(0); slot < duration; slot += 10 * time.Second {
				frame, _ := store.TrickplayFrame("key", slot)
				cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame))
				if err != nil {
					t.Fatalf("slot %s: %v", slot, err)
				}
				if shown := time.Duration(cfg.Height-16) * time.Second; shown > slot || slot-shown >= interval {
					t.Fatalf("slot %s shows %s", slot, shown)
				}
			}
		})
	}
}

// The film is read once per playback to find its stored preview, however many
// sheets are asked for. A preview that is made meanwhile is still found.
func TestStoredPreviewReadsTheFilmOnce(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	full, err := MarshalBIF([]BIFFrame{{JPEG: frame.Bytes()}, {Time: 10 * time.Second, JPEG: frame.Bytes()}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "index-sd.bif")
	looks := 0
	store := NewThumbnails(ThumbOptions{Runner: &previewBatchRunner{}, FFmpeg: "ffmpeg", CacheDir: t.TempDir(), OnDemand: true,
		PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
		StoredPreview: func(string) string { looks++; return path }})
	t.Cleanup(func() { _ = store.Close() })
	play := func() (core.TrickplaySource, context.CancelFunc) {
		life, stop := context.WithCancel(t.Context())
		return core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video", Info: core.MediaInfo{Duration: time.Hour}, LocalLifetime: life}, stop
	}
	src, stop := play()
	for sheet := range 5 {
		src.Request = &core.TrickplayRequest{Start: time.Duration(sheet) * 2 * time.Minute, Slots: 12}
		store.RequestTrickplay(t.Context(), src)
		store.wg.Wait()
	}
	if got := store.StoredTrickplayIndex(src); got != "" || looks != 1 {
		t.Fatalf("index %q after %d reads of the film, want none after 1", got, looks)
	}
	if err := os.WriteFile(path, full, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := store.StoredTrickplayIndex(src); got != path || looks != 1 {
		t.Fatalf("index %q after %d reads of the film, want the new one after 1", got, looks)
	}
	stop()
	next, stopNext := play()
	defer stopNext()
	if got := store.StoredTrickplayIndex(next); got != path || looks != 2 || len(store.storedPaths) != 1 {
		t.Fatalf("the next playback: index %q, %d reads, %d remembered", got, looks, len(store.storedPaths))
	}
}

// localSeekRunner answers each seek in a local file with a frame of its own size.
type localSeekRunner struct{ seeks int }

func (r *localSeekRunner) Start(Command) (Process, error) { return nil, errors.New("unexpected") }

func (r *localSeekRunner) Run(_ context.Context, cmd Command) error {
	r.seeks++
	return jpeg.Encode(cmd.Stdout, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil)
}

// A place that somebody points at is answered from the stored preview, and
// nothing is made ahead of time for a local file. The preview can turn up and
// go away while the file plays: the places stay the same ones.
func TestStoredPreviewAnswersAPointedPlace(t *testing.T) {
	const duration = 10 * time.Minute
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	var frames []BIFFrame
	for at := time.Duration(0); at < duration; at += 2 * time.Second {
		frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
	}
	index, err := MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	every := bytes.Repeat([]byte{0xff}, 8)
	every[7] = 0x0f // 60 places
	type fixture struct {
		store  *Thumbnails
		runner *localSeekRunner
		path   string
		point  func(slot int) // as a sheet read with a place does, a report of the play before it
		slots  func() []byte
	}
	start := func(t *testing.T) fixture {
		f := fixture{runner: &localSeekRunner{}, path: filepath.Join(t.TempDir(), "index-sd.bif")}
		unexpected := func() { t.Error("something was looked for ahead of time") }
		f.store = NewThumbnails(ThumbOptions{Runner: f.runner, FFmpeg: "ffmpeg", CacheDir: t.TempDir(), OnDemand: true,
			PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
			StoredPreview: func(string) string { return f.path },
			Ahead: PreviewAhead{Spacing: 10 * time.Second,
				MayWork:   func(*core.StreamInfo) bool { unexpected(); return false },
				HeldParts: func(string) int { unexpected(); return 0 },
				Held:      func(string) (func(time.Duration) bool, bool) { unexpected(); return nil, false },
				HeldInput: func(context.Context, string, time.Duration) (string, func(), error) {
					unexpected()
					return "", func() {}, errors.New("unexpected")
				},
			}})
		t.Cleanup(func() { _ = f.store.Close() })
		src := core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video", LocalLifetime: t.Context(), Info: core.MediaInfo{
			Duration: duration, KeyframesSource: core.KeyframeIndexMKVCues, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
		f.point = func(slot int) {
			played := src
			played.AvailableUntil = time.Minute
			f.store.EnsureTrickplay(t.Context(), played)
			for _, req := range []core.TrickplayRequest{{Start: time.Duration(slot) * 10 * time.Second, Slots: 1, Pointed: true},
				{Start: time.Duration(slot-slot%10) * 10 * time.Second, Slots: 10, Pointed: true}} {
				asked := src
				asked.Request = &req
				f.store.RequestTrickplay(t.Context(), asked)
				f.store.wg.Wait()
			}
		}
		f.slots = func() []byte { state, _ := f.store.TrickplayState("key", duration); return state.Slots }
		return f
	}
	t.Run("stored from the beginning", func(t *testing.T) {
		f := start(t)
		if err := os.WriteFile(f.path, index, 0o600); err != nil {
			t.Fatal(err)
		}
		f.point(37)
		if f.runner.seeks != 0 || !bytes.Equal(f.slots(), every) {
			t.Fatalf("%d seeks in the film, places %x", f.runner.seeks, f.slots())
		}
	})
	t.Run("stored while it plays, and gone again", func(t *testing.T) {
		f := start(t)
		f.point(13)
		if want := []byte{0, 0xfc, 0x0f}; f.runner.seeks != 10 || !bytes.Equal(bytes.TrimRight(f.slots(), "\x00"), want) {
			t.Fatalf("%d seeks in the film, places %x, want %x", f.runner.seeks, f.slots(), want)
		}
		own, _ := f.store.TrickplayFrame("key", 130*time.Second)
		if err := os.WriteFile(f.path, index, 0o600); err != nil {
			t.Fatal(err)
		}
		f.point(37)
		kept, _ := f.store.TrickplayFrame("key", 130*time.Second)
		if f.runner.seeks != 10 || !bytes.Equal(f.slots(), every) || !bytes.Equal(own, kept) {
			t.Fatalf("%d seeks in the film, places %x, the frame that was there stays: %v", f.runner.seeks, f.slots(), bytes.Equal(own, kept))
		}
		if err := os.Remove(f.path); err != nil {
			t.Fatal(err)
		}
		before, _ := f.store.TrickplayState("key", duration)
		f.point(52)
		after, _ := f.store.TrickplayState("key", duration)
		if f.runner.seeks != 10 || !bytes.Equal(f.slots(), every) || before.Revision != after.Revision {
			t.Fatalf("%d seeks in the film, places %x, revision %d then %d", f.runner.seeks, f.slots(), before.Revision, after.Revision)
		}
	})
}

func TestStoredPreviewDoesNotWaitForExtraction(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	// The index ends one frame before the video does.
	var frames []BIFFrame
	for at := time.Duration(0); at < 2*time.Minute; at += 10 * time.Second {
		frames = append(frames, BIFFrame{Time: at, JPEG: frame.Bytes()})
	}
	full, err := MarshalBIF(frames)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "index-sd.bif")
	if err := os.WriteFile(path, full, 0600); err != nil {
		t.Fatal(err)
	}
	store := NewThumbnails(ThumbOptions{Runner: &previewBatchRunner{}, FFmpeg: "ffmpeg", CacheDir: t.TempDir(), OnDemand: true,
		StoredPreview: func(string) string { return path }})
	t.Cleanup(func() { _ = store.Close() })
	store.sem <- struct{}{} // another title holds the only extraction slot
	t.Cleanup(func() { <-store.sem })
	src := core.TrickplaySource{ReleaseID: core.LocalTrickplayCachePrefix + "key", InputURL: "http://example.test/video",
		Info: core.MediaInfo{Duration: 2*time.Minute + 5*time.Second}, LocalLifetime: context.Background()}
	for _, at := range []time.Duration{70 * time.Second, 0, 124 * time.Second} {
		src.Request = &core.TrickplayRequest{Start: at, Slots: 1}
		store.RequestTrickplay(context.Background(), src)
		deadline := time.Now().Add(5 * time.Second)
		for {
			if got, ok := store.TrickplayFrame(src.ReleaseID, at); ok && bytes.Equal(got, frame.Bytes()) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no stored frame at %s while the extraction slot is busy", at)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// Only the end of the video falls back to the frame before. A gap in the middle
// has none, so it is extracted.
func TestStoredPreviewWithAGap(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 16, 9)), nil); err != nil {
		t.Fatal(err)
	}
	store := NewThumbnails(ThumbOptions{Runner: &previewBatchRunner{}, FFmpeg: "ffmpeg", OnDemand: true})
	t.Cleanup(func() { _ = store.Close() })
	key := core.LocalTrickplayCachePrefix + "key"
	store.mu.Lock()
	entry := store.entryLocked(key)
	entry.duration, entry.storedLoaded = 65*time.Second, true
	for _, at := range []time.Duration{0, 10, 20, 40, 50} { // no 30, and none at the end
		entry.frames[at*time.Second] = frame.Bytes()
	}
	store.mu.Unlock()
	for at, want := range map[time.Duration]bool{25 * time.Second: true, 35 * time.Second: false, 64 * time.Second: true} {
		if _, ok := store.TrickplayFrame(key, at); ok != want {
			t.Errorf("frame at %s: %t, want %t", at, ok, want)
		}
	}
}

type storedPreviewFilm struct {
	core.MediaSource
	*os.File
}

func (f storedPreviewFilm) LocalFile() *os.File { return f.File }
func (storedPreviewFilm) Name() string          { return "film" }
func (storedPreviewFilm) ReleaseID() string     { return "film" }
func (storedPreviewFilm) Close() error          { return nil }
func (f storedPreviewFilm) ReadAt(p []byte, off int64) (int, error) {
	return f.File.ReadAt(p, off)
}

// A film can be replaced just after its key was made. The stored preview of the
// new one must not get under that key.
func TestStoredPreviewOfAReplacedFilm(t *testing.T) {
	for name, replace := range map[string]func(film string) error{
		"not at all": func(string) error { return nil },
		"in place":   func(film string) error { return os.WriteFile(film, []byte("another film"), 0o600) },
		"renamed": func(film string) error {
			return errors.Join(os.WriteFile(film+".new", []byte("another film"), 0o600), os.Rename(film+".new", film))
		},
	} {
		t.Run(name, func(t *testing.T) {
			film, index := filepath.Join(t.TempDir(), "film"), filepath.Join(t.TempDir(), "index-sd.bif")
			if err := errors.Join(os.WriteFile(film, []byte("film"), 0o600), os.WriteFile(index, storedIndex(t, 2*time.Minute), 0o600)); err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(film)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			play := &core.PlaySession{Resolution: &core.Resolution{Release: core.Release{ID: "film"}}, Source: storedPreviewFilm{File: file}}
			key := core.TrickplayCacheKey(play)
			if key == "" {
				t.Fatal("no key")
			}
			store := NewThumbnails(ThumbOptions{Runner: &previewBatchRunner{}, FFmpeg: "ffmpeg", CacheDir: t.TempDir(), OnDemand: true,
				PreviewInput:  func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
				StoredPreview: func(string) string { return index }})
			defer store.Close()
			if err := replace(film); err != nil {
				t.Skip(err) // an open file can't be replaced here
			}
			store.RequestTrickplay(t.Context(), core.TrickplaySource{ReleaseID: key, InputURL: "http://example.test/video", LocalLifetime: t.Context(),
				Info: core.MediaInfo{Duration: 2 * time.Minute}, Current: func() bool { return core.TrickplayCacheKey(play) == key },
				Request: &core.TrickplayRequest{Slots: 1, Pointed: true}})
			store.wg.Wait()
			if frame, _ := store.TrickplayFrame(key, 0); (len(frame) != 0) != (name == "not at all") {
				t.Errorf("a picture of %d bytes under the first film's key", len(frame))
			}
		})
	}
}

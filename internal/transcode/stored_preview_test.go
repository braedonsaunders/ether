package transcode

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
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

// Finding the index reads both ends of the film. A stalled mount can keep
// that call in the kernel even after the preview job has been canceled.
func TestStalledStoredPreview(t *testing.T) {
	for _, action := range []string{"extract", "close"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}), make(chan struct{})
				store := NewThumbnails(ThumbOptions{Runner: &localSeekRunner{}, FFmpeg: "ffmpeg", OnDemand: true,
					PreviewInput: func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil },
					StoredPreview: func(string) string {
						close(started)
						<-release
						return ""
					}})
				defer store.Close()
				defer close(release)
				src := core.TrickplaySource{ReleaseID: "key", InputURL: "http://example.test/video",
					Info: core.MediaInfo{Duration: time.Minute}, LocalLifetime: t.Context(),
					Request: &core.TrickplayRequest{Slots: 1}}
				store.RequestTrickplay(t.Context(), src)
				<-started
				if action == "close" {
					closed := make(chan struct{})
					go func() { store.Close(); close(closed) }()
					synctest.Wait()
					select {
					case <-closed:
					default:
						t.Error("Close is waiting for the stored preview")
					}
					return
				}
				time.Sleep(core.LocalStartupLimit)
				synctest.Wait()
				if _, ok := store.TrickplayFrame("key", 0); !ok {
					t.Error("no extracted frame after the local read limit")
				}
				src.Request = &core.TrickplayRequest{Start: 10 * time.Second, Slots: 1}
				store.RequestTrickplay(t.Context(), src)
				synctest.Wait()
				if _, ok := store.TrickplayFrame("key", 10*time.Second); !ok {
					t.Error("another frame waited for the same stalled read")
				}
			})
		})
	}
}

func storedTestIndex(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "index-sd.bif")
	data, err := MarshalBIF([]BIFFrame{{JPEG: fakeJPEG(1, 64)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStoredPreviewWaitsForRoom(t *testing.T) {
	path := storedTestIndex(t)
	synctest.Test(t, func(t *testing.T) {
		// The clock must also see waits for a reader slot.
		original := storedPreviewWorkers
		storedPreviewWorkers = make(chan struct{}, cap(original))
		defer func() { storedPreviewWorkers = original }()
		release, finishSlow := make(chan struct{}), make(chan struct{})
		store := NewThumbnails(ThumbOptions{OnDemand: true, StoredPreview: func(input string) string {
			<-release
			if input == "slow" {
				<-finishSlow
			}
			return path
		}})
		defer store.Close()
		read := func(input string) string {
			return store.StoredTrickplayIndex(core.TrickplaySource{InputURL: input, LocalLifetime: t.Context()})
		}
		count := cap(storedPreviewWorkers)
		results := make(chan string, count+1)
		for i := range count {
			go func() { results <- read(strconv.Itoa(i)) }()
		}
		synctest.Wait()
		go func() { results <- read("waiting") }()
		slow := make(chan string, 1)
		go func() { slow <- read("slow") }()
		time.Sleep(10 * time.Second)
		if len(results) != 0 || len(slow) != 0 {
			t.Error("a busy reader was treated as a missing index")
		}
		close(release)
		for range count + 1 {
			if got := <-results; got != path {
				t.Errorf("stored index = %q, want %q", got, path)
			}
		}
		time.Sleep(core.LocalStartupLimit - 10*time.Second)
		synctest.Wait()
		if len(slow) != 1 || len(storedPreviewWorkers) != 1 {
			t.Error("the wait should end at the original deadline with the read still holding its slot")
		}
		close(finishSlow)
		synctest.Wait()
		if got := <-slow; got != "" {
			t.Error("used an index that arrived after the deadline")
		}
	})
}

func TestStoredPreviewTimeoutLastsForPlay(t *testing.T) {
	path := storedTestIndex(t)
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		store := NewThumbnails(ThumbOptions{OnDemand: true, StoredPreview: func(input string) string {
			if input == "stalled" {
				close(started)
				<-release
			}
			return path
		}})
		defer store.Close()
		src := core.TrickplaySource{InputURL: "stalled", LocalLifetime: t.Context()}
		result := make(chan string, 1)
		go func() { result <- store.StoredTrickplayIndex(src) }()
		<-started
		healthy := core.TrickplaySource{InputURL: "healthy", LocalLifetime: t.Context()}
		if got := store.StoredTrickplayIndex(healthy); got != path {
			t.Error("a stalled share prevented a read from a working one")
		}
		if got := <-result; got != "" {
			t.Error("the stalled read returned an index")
		}
		// Even if the outstanding call completes, the next seek uses
		// Ether's own frames for the rest of this play.
		close(release)
		synctest.Wait()
		start := time.Now()
		if got := store.StoredTrickplayIndex(src); got != "" || time.Since(start) != 0 {
			t.Errorf("tried the timed-out index again: %q", got)
		}
	})
}

func TestStoredPreviewWaitEndsWithPlay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		store := NewThumbnails(ThumbOptions{OnDemand: true, StoredPreview: func(string) string {
			close(started)
			<-release
			return ""
		}})
		defer store.Close()
		defer close(release)
		life, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			store.StoredTrickplayIndex(core.TrickplaySource{InputURL: "film", LocalLifetime: life})
			close(done)
		}()
		<-started
		stop()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("stored index request outlived the play")
		}
	})
}

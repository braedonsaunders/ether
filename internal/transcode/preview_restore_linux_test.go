//go:build linux

package transcode

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/sys/unix"
)

func TestAheadRestoreIsWatchedBeforeReadingDisk(t *testing.T) {
	watched := make(chan context.CancelFunc, 1)
	idle := make(chan struct{}, 1)
	store := NewThumbnails(ThumbOptions{FFmpeg: "ffmpeg", OnDemand: true, CacheDir: t.TempDir(), Ahead: PreviewAhead{
		Spacing: 10 * time.Second,
		MayWork: func(*core.StreamInfo) bool { return true },
		WatchPlayback: func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			watched <- cancel
			return ctx, cancel
		},
		Idle: func() {
			select {
			case idle <- struct{}{}:
			default:
			}
		},
		HeldParts: func(string) int { return 1 },
		Held: func(string) (func(time.Duration) bool, bool) {
			return func(time.Duration) bool { return true }, false
		},
		HeldInput: func(context.Context, string, time.Duration) (string, func(), error) {
			t.Error("the ahead worker started reading the source while restoring its cache")
			return "", nil, core.ErrNotAvailable
		},
	}})
	defer store.Close()
	const key = "restore"
	path := store.previewFile(key, false)
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	src := core.TrickplaySource{ReleaseID: key, InputURL: "http://127.0.0.1/fixture",
		Info: core.MediaInfo{Duration: time.Minute, KeyframesSource: core.KeyframeIndexMKVCues,
			Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
	keyframesEvery(&src, 10*time.Second)
	store.EnsureTrickplay(t.Context(), src)
	var writer *os.File
	for deadline := time.Now().Add(3 * time.Second); writer == nil; {
		fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			writer = os.NewFile(uintptr(fd), path)
			break
		}
		if err != unix.ENXIO || time.Now().After(deadline) {
			t.Fatalf("ahead worker did not open the preview: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	defer writer.Close()
	select {
	case cancel := <-watched:
		cancel()
		select {
		case <-idle:
		case <-time.After(3 * time.Second):
			t.Error("playback did not end the restore while the cache read was stalled")
		}
	default:
		t.Error("restore started a disk read without the playback watch")
	}
	closed := make(chan struct{})
	go func() { defer close(closed); _ = store.Close() }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Error("a stalled preview restoration prevented shutdown")
		_ = writer.Close()
		<-closed
	}
}

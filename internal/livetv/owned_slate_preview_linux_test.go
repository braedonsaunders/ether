//go:build linux

package livetv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/transcode"
	"golang.org/x/sys/unix"
)

func TestSlateEncoderYieldsSpeculativePreviews(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg absent")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe absent")
	}
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	if err := unix.Mkfifo(release, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_TEST_SLATE_STARTED", ready)
	t.Setenv("ETHER_TEST_SLATE_RELEASE", release)
	t.Setenv("ETHER_TEST_SLATE_FFMPEG", ffmpeg)
	path := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" + `
for arg do
	case "$arg" in
		*/slate.m3u8)
			: > "$ETHER_TEST_SLATE_STARTED"
			read -r line < "$ETHER_TEST_SLATE_RELEASE"
			exit 1
			;;
	esac
done
exec "$ETHER_TEST_SLATE_FFMPEG" "$@"
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	m, err := transcode.New(config.Transcode{FFmpegPath: path, FFprobePath: ffprobe, TempDir: dir}, nil, transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	s := testService(t, Options{Transcoder: m})
	idle := m.MayPreviewAhead(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	var encodeErr error
	go func() {
		defer close(done)
		_, encodeErr = s.encodeSlate(ctx, Channel{ID: "fixture", Name: "Fixture"}, (slateProfile{
			width: 160, height: 90, segment: 100 * time.Millisecond,
		}).normalized())
	}()
	defer func() { cancel(); <-done }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("synthetic slate encoder did not start")
		}
		time.Sleep(time.Millisecond)
	}
	if !m.ConvertsOnProcessor() || m.MayPreviewAhead(nil) {
		t.Error("the running slate encoder did not block speculative previews")
	}
	cancel()
	<-done
	if encodeErr == nil || m.ConvertsOnProcessor() || m.MayPreviewAhead(nil) != idle {
		t.Fatalf("after the encoder exited: err=%v converting=%v", encodeErr, m.ConvertsOnProcessor())
	}
}

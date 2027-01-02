package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// pictureRunner makes every picture at once.
type pictureRunner struct{ frame []byte }

func (pictureRunner) Start(transcode.Command) (transcode.Process, error) {
	return nil, errors.New("previews only run to their end")
}

func (r pictureRunner) Run(_ context.Context, cmd transcode.Command) error {
	if cmd.Stdout != nil {
		_, err := cmd.Stdout.Write(r.frame)
		return err
	}
	var err error
	out := filepath.Ext(cmd.Args[len(cmd.Args)-1])
	for i, arg := range cmd.Args { // one run can make several
		if filepath.IsAbs(arg) && filepath.Ext(arg) == out && cmd.Args[max(0, i-1)] != "-i" {
			err = errors.Join(err, os.WriteFile(arg, r.frame, 0600))
		}
	}
	return err
}

// The picture somebody points at takes no place among the conversions. A sheet does.
func TestPointedPreviewWaitsForNoConversion(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	const slot = 50 // not on a whole minute
	apps := map[string]func(*core.TrickplaySource){
		"Plex": func(src *core.TrickplaySource) {
			src.Viewer = t.Context()
			src.Request = &core.TrickplayRequest{Start: (slot - 1) * 10 * time.Second, Slots: 3}
		},
		"a local file": func(src *core.TrickplaySource) {
			src.LocalLifetime = t.Context()
			src.Request = &core.TrickplayRequest{Start: slot * 10 * time.Second, Slots: 1}
		},
	}
	for _, state := range []string{"converting on the processor", "held, with its place"} {
		for name, ask := range apps {
			t.Run(state+", "+name, func(t *testing.T) {
				log := slog.New(slog.NewTextHandler(io.Discard, nil))
				tc, err := transcode.New(config.Transcode{MaxTranscodes: 1, HWAccel: transcode.AccelNone, TempDir: t.TempDir()}, log, transcode.WithRunner(fakeHWRunner{}))
				if err != nil {
					t.Fatal(err)
				}
				defer tc.Close()
				a := &App{playback: newTicketTestPlayback(t, "mkv"), transcoder: tc}
				_, end, err := tc.AcquireTranscodeSlot(t.Context(), transcode.SlotViewer)
				if err != nil {
					t.Fatal(err)
				}
				defer end()
				var converting atomic.Bool
				converting.Store(state == "converting on the processor")
				thumbs := transcode.NewThumbnails(transcode.ThumbOptions{Runner: pictureRunner{frame.Bytes()}, FFmpeg: "ffmpeg", OnDemand: true, Logger: log,
					WaitForPlayback: a.waitForPreviewCapacity, Converting: converting.Load,
					PreviewInput: func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil }})
				defer thumbs.Close()
				there := func(key string, slot int) bool {
					sheet, ok := thumbs.TrickplaySheetSnapshot(key, time.Hour, slot, 1)
					return ok && !sheet.Fallback && len(sheet.Cells) == 1 && len(sheet.Cells[0]) != 0
				}
				comes := func(key string, slot int) bool {
					for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
						if there(key, slot) {
							return true
						}
					}
					return false
				}
				source := func(key string) core.TrickplaySource {
					return core.TrickplaySource{ReleaseID: key, InputURL: "http://127.0.0.1/" + key, Info: core.MediaInfo{Duration: time.Hour,
						Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}}}
				}
				for _, title := range []string{"first", "next"} {
					src := source(title)
					ask(&src)
					thumbs.RequestTrickplay(t.Context(), src)
					if !comes(title, slot) {
						t.Fatalf("the %s picture waits for the conversion", title)
					}
				}
				sheet := source("sheet")
				sheet.Request = &core.TrickplayRequest{Start: 1000 * time.Second, Slots: 10}
				thumbs.RequestTrickplay(t.Context(), sheet)
				time.Sleep(300 * time.Millisecond)
				if there("sheet", 102) {
					t.Error("the sheet did not wait")
				}
				converting.Store(false)
				end()
				if !comes("sheet", 109) {
					t.Error("the sheet was not made after the conversion")
				}
			})
		}
	}
}

// A play that is starting still goes before the picture somebody points at.
func TestPointedPreviewWaitsForAStartingPlay(t *testing.T) {
	a := &App{playback: newTicketTestPlayback(t, "mkv")}
	opening, open := make(chan struct{}), make(chan struct{})
	in := core.KindInput{Title: &core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, Title: "Film"}}
	in.OpenCandidate = func(context.Context, []string) (core.MediaSource, core.Release, error) {
		close(opening)
		<-open
		return nil, core.Release{}, core.ErrNotAvailable
	}
	started := make(chan struct{})
	go func() {
		defer close(started)
		_, _ = a.prepareAdapterTicketRange(t.Context(), &core.Viewer{ID: 1}, "test", "token", -1, nil, in, "", "")
	}()
	<-opening
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := a.waitForPreviewCapacity(ctx, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("beside a play that is starting: %v", err)
	}
	close(open)
	<-started
	gone, leave := context.WithCancel(t.Context())
	leave()
	if _, _, err := a.waitForPreviewCapacity(gone, true); !errors.Is(err, context.Canceled) {
		t.Errorf("for somebody who has left: %v", err)
	}
	_, release, err := a.waitForPreviewCapacity(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// A sheet that waits for a conversion's place keeps nobody waiting who points
// at a picture, on the same title or on another one.
func TestPointedPreviewWaitsForNoSheet(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	const slot = 50 // not on a whole minute
	for _, title := range []string{"the same title", "another title"} {
		t.Run(title, func(t *testing.T) {
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			tc, err := transcode.New(config.Transcode{MaxTranscodes: 1, HWAccel: transcode.AccelNone, TempDir: t.TempDir()}, log, transcode.WithRunner(fakeHWRunner{}))
			if err != nil {
				t.Fatal(err)
			}
			defer tc.Close()
			a := &App{playback: newTicketTestPlayback(t, "mkv"), transcoder: tc}
			// The conversion is held and keeps its place.
			_, end, err := tc.AcquireTranscodeSlot(t.Context(), transcode.SlotViewer)
			if err != nil {
				t.Fatal(err)
			}
			defer end()
			waits := make(chan struct{}, 8) // a preview that wants a place
			thumbs := transcode.NewThumbnails(transcode.ThumbOptions{Runner: pictureRunner{frame.Bytes()}, FFmpeg: "ffmpeg", OnDemand: true, Logger: log,
				WaitForPlayback: func(ctx context.Context, pointed bool) (context.Context, func(), error) {
					if !pointed {
						select {
						case waits <- struct{}{}:
						default:
						}
					}
					return a.waitForPreviewCapacity(ctx, pointed)
				},
				PreviewInput: func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil }})
			defer thumbs.Close()
			comes := func(key string, slot int) bool {
				for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
					if sheet, ok := thumbs.TrickplaySheetSnapshot(key, time.Hour, slot, 1); ok && !sheet.Fallback && len(sheet.Cells) == 1 && len(sheet.Cells[0]) != 0 {
						return true
					}
				}
				return false
			}
			source := func(key string, start, slots int) core.TrickplaySource {
				return core.TrickplaySource{ReleaseID: key, InputURL: "http://127.0.0.1/" + key, Info: core.MediaInfo{Duration: time.Hour,
					Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
					Request: &core.TrickplayRequest{Start: time.Duration(start) * 10 * time.Second, Slots: slots}}
			}
			thumbs.RequestTrickplay(t.Context(), source("the same title", 100, 10))
			<-waits
			hover := source(title, slot-1, 3) // as the Plex apps ask
			hover.Viewer = t.Context()
			thumbs.RequestTrickplay(t.Context(), hover)
			if !comes(title, slot) {
				t.Error("the picture waits behind the sheet")
			}
			end()
			if !comes("the same title", 109) {
				t.Error("the sheet was not made after the conversion")
			}
		})
	}
}

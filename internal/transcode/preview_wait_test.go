package transcode

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// heldPreviewRunner keeps each extraction running until finish or its end.
type heldPreviewRunner struct {
	mu            sync.Mutex
	running, made int
	release       chan struct{}
	frame         []byte
}

func (*heldPreviewRunner) Start(Command) (Process, error) { panic("previews are bounded runs") }

func (r *heldPreviewRunner) Run(ctx context.Context, cmd Command) error {
	r.mu.Lock()
	r.running++
	release := r.release
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.running--; r.mu.Unlock() }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-release:
	}
	r.mu.Lock()
	r.made++
	r.mu.Unlock()
	_, err := cmd.Stdout.Write(r.frame)
	return err
}

func (r *heldPreviewRunner) finish() {
	r.mu.Lock()
	close(r.release)
	r.release = make(chan struct{})
	r.mu.Unlock()
}

// heldFilmRunner starts conversions that run until they are stopped.
type heldFilmRunner struct{ Runner }

func (heldFilmRunner) Start(Command) (Process, error) {
	return &heldFilm{done: make(chan struct{})}, nil
}

type heldFilm struct {
	done chan struct{}
	once sync.Once
}

func (p *heldFilm) Done() <-chan struct{} { return p.done }
func (*heldFilm) Err() error              { return nil }
func (p *heldFilm) Stop()                 { p.once.Do(func() { close(p.done) }) }
func (*heldFilm) Pause() error            { return nil }
func (*heldFilm) Resume() error           { return nil }

// No preview runs beside a conversion on the processor, but the one picture
// somebody points at. While the conversion is held, and after it, they go on.
func TestPreviewsGiveWayToTheProcessor(t *testing.T) {
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, steps string
		want        string // after each step: previews running/made so far
	}{
		{"nothing on the processor, or a film on the card", "sheets finish finish finish", "2/0 2/2 2/4 0/6"},
		{"a film begins while two run, and ends", "sheets finish film end finish finish", "2/0 2/2 0/2 2/2 2/4 0/6"},
		{"a film runs already", "film sheets end finish finish finish", "0/0 0/0 2/0 2/2 2/4 0/6"},
		{"somebody points meanwhile", "film sheets point finish point finish end finish finish finish", "0/0 0/0 1/0 0/1 1/1 0/2 2/2 2/4 2/6 0/8"},
		{"somebody moves along the bar meanwhile", "film point point point finish finish finish", "0/0 1/0 1/0 1/0 1/1 0/2 0/2"},
		{"films come and go without time for a picture", "sheets film end film end finish", "2/0 0/0 2/0 0/0 0/0 0/0"},
		{"the film is held, and goes on", "film sheets hold finish on hold finish finish end", "0/0 0/0 2/0 2/2 0/2 2/2 2/4 0/6 0/6"},
		{"the film ends while it is held", "film hold sheets end finish film finish", "0/0 0/0 2/0 2/0 2/2 0/2 0/2"},
		{"five short holds", "film long hold finish on hold finish on hold finish on hold finish on hold finish", "0/0 0/0 1/0 1/1 0/1 1/1 1/2 0/2 1/2 1/3 0/3 1/3 1/4 0/4 1/4 0/5"},
		{"a streamed title, three short holds", "film streamed hold finish on hold finish on hold finish", "0/0 0/0 4/0 4/4 0/4 4/4 2/8 0/8 2/8 0/10"},
		{"a streamed title without time for a picture", "film streamed hold on hold on hold", "0/0 0/0 4/0 0/0 4/0 0/0 0/0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var converting atomic.Int32
				films := hardwareRunner{Runner: heldFilmRunner{}, gate: &hardwareCapacity{}, log: slog.New(slog.DiscardHandler), processor: &converting}
				var film Process
				runner := &heldPreviewRunner{release: make(chan struct{}), frame: frame.Bytes()}
				store := NewThumbnails(ThumbOptions{Runner: runner, FFmpeg: "ffmpeg", OnDemand: true, SeekSheetTimeout: 20 * time.Second, Converting: func() bool { return converting.Load() > 0 },
					PreviewInput: func(_ context.Context, input string) (string, func(), error) { return input, func() {}, nil }})
				defer store.Close()
				store.sem = make(chan struct{}, 2) // two at a time
				ask := func(key string, slot, slots int, streamed bool) {
					src := core.TrickplaySource{ReleaseID: key, InputURL: "/film.mkv", LocalLifetime: t.Context(),
						Info:    core.MediaInfo{Duration: 2 * time.Hour, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
						Request: &core.TrickplayRequest{Start: time.Duration(slot) * store.interval, Slots: slots, EarlyFrame: streamed}}
					if streamed {
						src.LocalLifetime = nil
					}
					store.RequestTrickplay(t.Context(), src)
				}
				at := 100
				var got []string
				for _, step := range strings.Fields(tc.steps) {
					switch step {
					case "sheets":
						ask("one", 0, 3, false)
						ask("two", 0, 3, false)
					case "long":
						ask("one", 0, 5, false)
					case "streamed":
						ask("one", 0, 10, true)
					case "point":
						ask("one", at, 1, false)
						at++
					case "film":
						var err error
						if film, err = films.Start(Command{Args: []string{"-i", "film", "-c:v", "libx264", "out"}}); err != nil {
							t.Fatal(err)
						}
					case "hold":
						_ = film.Pause()
					case "on":
						_ = film.Resume()
					case "end":
						film.Stop()
					case "finish":
						runner.finish()
					}
					time.Sleep(time.Second)
					synctest.Wait()
					runner.mu.Lock()
					got = append(got, fmt.Sprintf("%d/%d", runner.running, runner.made))
					runner.mu.Unlock()
				}
				if film != nil {
					film.Stop()
					synctest.Wait()
				}
				if converting.Load() != 0 {
					t.Errorf("%d conversions still count", converting.Load())
				}
				if got := strings.Join(got, " "); got != tc.want {
					t.Errorf("after %s\n got %s\nwant %s", tc.steps, got, tc.want)
				}
			})
		})
	}
}

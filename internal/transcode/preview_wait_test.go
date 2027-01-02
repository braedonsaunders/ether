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

// A blocked streaming request and a ready local request can use the same
// preview slot. Neither row depends on how long admission takes.
func TestPreviewAdmissionLeavesPlaceForLocalPicture(t *testing.T) {
	for _, pointed := range []bool{false, true} {
		t.Run(fmt.Sprintf("pointed=%v", pointed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runner := &heldPreviewRunner{release: make(chan struct{})}
				waiting := make(chan struct{})
				left := make(chan struct{})
				store := NewThumbnails(ThumbOptions{
					Runner: runner, FFmpeg: "ffmpeg", OnDemand: true,
					Converting: func() bool { return pointed },
					WaitForPlayback: func(ctx context.Context, gotPointed bool) (context.Context, func(), error) {
						if gotPointed != pointed {
							t.Errorf("pointed admission = %v, want %v", gotPointed, pointed)
						}
						close(waiting)
						<-ctx.Done()
						close(left)
						return nil, nil, ctx.Err()
					},
					PreviewInput: func(_ context.Context, input string) (string, func(), error) {
						return input, func() {}, nil
					},
				})
				defer store.Close()
				store.sem = make(chan struct{}, 1)
				stream := core.TrickplaySource{ReleaseID: "stream", InputURL: "https://example.invalid/movie",
					Info: core.MediaInfo{Duration: time.Minute}, Request: &core.TrickplayRequest{Slots: 2, EarlyFrame: true}}
				viewer, cancelViewer := context.WithCancel(t.Context())
				defer cancelViewer()
				if pointed {
					stream.Viewer = viewer
					stream.Request = &core.TrickplayRequest{Slots: 1}
				}
				store.RequestTrickplay(t.Context(), stream)
				<-waiting
				local := core.TrickplaySource{ReleaseID: "local", InputURL: "/movie.mkv", LocalLifetime: t.Context(),
					Info: stream.Info, Request: &core.TrickplayRequest{Slots: 1}}
				store.RequestTrickplay(t.Context(), local)
				synctest.Wait()
				if runner.running != 1 {
					t.Errorf("local picture did not reach extraction while the stream waited")
				}
				if pointed {
					cancelViewer()
				} else {
					store.SetPreviewEnabled(false)
				}
				synctest.Wait()
				select {
				case <-left:
				default:
					t.Error("canceling the waiting preview did not end admission wait")
				}
				store.SetPreviewEnabled(false)
				synctest.Wait()
				if len(store.sem) != 0 || len(store.pointed) != 0 {
					t.Error("canceled previews kept a place")
				}
			})
		})
	}
}

// A conversion can begin and end during admission. The sheet's next run
// still needs a preview place even when it never sees the conversion itself.
func TestPreviewAdmissionRetryKeepsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &heldPreviewRunner{release: make(chan struct{})}
		waiting := make(chan struct{})
		var processorChecks atomic.Int32
		waits := 0
		store := NewThumbnails(ThumbOptions{
			Runner: runner, FFmpeg: "ffmpeg", OnDemand: true,
			Converting: func() bool {
				// The worker selects a place, then checks whether to wait.
				// The next check belongs to the admission context's monitor.
				if processorChecks.Add(1) == 3 {
					<-waiting
					return true
				}
				return false
			},
			WaitForPlayback: func(ctx context.Context, _ bool) (context.Context, func(), error) {
				waits++
				if waits == 1 {
					close(waiting)
					<-ctx.Done()
					return nil, nil, ctx.Err()
				}
				return ctx, func() {}, nil
			},
			PreviewInput: func(_ context.Context, input string) (string, func(), error) {
				return input, func() {}, nil
			},
		})
		defer store.Close()
		store.sem = make(chan struct{}, 1)
		store.RequestTrickplay(t.Context(), core.TrickplaySource{
			ReleaseID: "sheet", InputURL: "https://example.invalid/movie",
			Info:    core.MediaInfo{Duration: time.Minute, Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1920, Height: 1080}}},
			Request: &core.TrickplayRequest{Slots: 2, EarlyFrame: true},
		})
		synctest.Wait()
		if waits != 2 || runner.running == 0 || len(store.sem) != 1 {
			t.Fatalf("retried sheet: %d admission waits, %d workers, %d preview places", waits, runner.running, len(store.sem))
		}
	})
}

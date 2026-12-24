package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// heldReadSource is a remote title of which some ranges are here. Each read
// of any other kind counts as one that asks the service.
type heldReadSource struct {
	*previewReadSource
	here  []mp4Range // what the look finds, sorted
	gone  []mp4Range // of that, thrown out before the read
	asked []mp4Range
}

func (s *heldReadSource) note(p []byte, off int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, mp4Range{off, off + int64(len(p))})
}
func (s *heldReadSource) ReadAt(p []byte, off int64) (int, error) {
	s.note(p, off)
	return s.previewReadSource.ReadAt(p, off)
}
func (s *heldReadSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	s.note(p, off)
	return s.previewReadSource.ReadAtContext(ctx, p, off)
}
func (s *heldReadSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	s.note(p, off)
	return s.previewReadSource.ReadAtPrefetchContext(ctx, p, off)
}

func (s *heldReadSource) HeldFrom(off, limit int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.here {
		if off >= r.start && off < r.end {
			return min(limit, r.end-off)
		}
	}
	return 0
}

func (s *heldReadSource) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	n := s.HeldFrom(off, int64(len(p)))
	s.mu.Lock()
	for _, r := range s.gone {
		if r.start < off+n && r.end > off {
			n = max(0, r.start-off)
		}
	}
	s.mu.Unlock()
	got, err := s.previewReadSource.ReadAt(p[:n], off)
	if n < int64(len(p)) && (err == nil || err == io.EOF) {
		err = core.ErrNotAvailable
	}
	return got, err
}

func (s *heldReadSource) set(here, gone []mp4Range) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.here, s.gone, s.asked = here, gone, nil
}

func (s *heldReadSource) take() []mp4Range {
	s.mu.Lock()
	defer s.mu.Unlock()
	asked := s.asked
	s.asked = nil
	return asked
}

// Frames made ahead of time never ask the title's service, whatever part of
// them is here, and show what a frame somebody asks for shows.
func TestPreviewAheadNeverAsksTheSource(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	video := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10,noise=alls=40:allf=t"}
	x264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2"}
	fragments := []string{"-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "2000000"}
	for _, c := range []struct {
		name, file string
		args       []string
		start      time.Duration
	}{
		{"Matroska", "a.mkv", x264, 0},
		{"Matroska from five seconds on", "a.mkv", slices.Concat(x264, []string{"-output_ts_offset", "5"}), 5 * time.Second},
		{"WebM", "a.webm", []string{"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-g", "4", "-keyint_min", "4"}, 0},
		{"MP4", "a.mp4", slices.Concat(x264, []string{"-movflags", "+faststart"}), 0},
		{"MP4 from five seconds on", "a.mp4", slices.Concat(x264, []string{"-output_ts_offset", "5", "-movflags", "+faststart"}), 5 * time.Second},
		{"MP4 in fragments", "a.mp4", slices.Concat(x264, fragments), 0},
		{"MP4 in fragments from one second on", "a.mp4", slices.Concat(x264, fragments), time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := previewFixture(t, ffmpeg, c.file, slices.Concat(video, c.args)...)
			if c.file != "a.mp4" {
				file = rearrangeMatroska(t, file, 0, false)
			}
			var held *heldReadSource
			h, _, info, input := playPreviewFixture(t, ffmpeg, file, c.start, func(src *previewReadSource) core.MediaSource {
				held = &heldReadSource{previewReadSource: src}
				return held
			})
			if len(info.Keyframes) != previewTestSlots {
				t.Fatalf("%d keyframes", len(info.Keyframes))
			}
			options := transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, Logger: slog.New(slog.DiscardHandler),
				PreviewInput: h.m.PreviewInput, IndexedPreviewInput: h.m.IndexedPreviewInput,
				Ahead: transcode.PreviewAhead{Spacing: 2 * time.Second}}
			waitQuiet(t, held)

			// The worker is through when a look finds nothing it could make.
			var mu sync.Mutex
			var looked time.Time
			found, opened := false, 0
			options.Ahead.Held = func(input string) func(time.Duration) bool {
				held := h.m.HeldPreviews(input)
				mu.Lock()
				defer mu.Unlock()
				looked, found = time.Now(), false
				if held == nil {
					return nil
				}
				return func(at time.Duration) bool {
					here := held(at)
					mu.Lock()
					defer mu.Unlock()
					found = found || here
					return here
				}
			}
			options.Ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
				mu.Lock()
				opened++
				mu.Unlock()
				return h.m.HeldPreviewInput(ctx, input, at)
			}
			ahead := func(release string, tries, pictures int) [][]byte {
				t.Helper()
				mu.Lock()
				looked, found, opened = time.Time{}, false, 0
				mu.Unlock()
				thumbs := transcode.NewThumbnails(options)
				defer thumbs.Close()
				thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: release, InputURL: input, Info: info})
				for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
					mu.Lock()
					through := !looked.IsZero() && !found && time.Since(looked) > 300*time.Millisecond
					mu.Unlock()
					if through {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s: the worker does not come to an end", release)
					}
				}
				snapshot, _ := thumbs.TrickplaySheetSnapshot(release, info.Duration, 0, previewTestSlots)
				got := 0
				for _, cell := range snapshot.Cells {
					if len(cell) != 0 {
						got++
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if got != pictures || opened != tries || got == previewTestSlots && snapshot.Fallback {
					t.Errorf("%s: %d pictures from %d tries, want %d from %d", release, got, opened, pictures, tries)
				}
				if asked := held.take(); len(asked) != 0 {
					t.Errorf("%s: asked the source for %v", release, asked)
				}
				return snapshot.Cells
			}

			all := []mp4Range{{0, int64(len(file))}}
			head, third, fourth := info.Keyframes[0].Offset, info.Keyframes[2].Offset, info.Keyframes[3].Offset
			held.set(nil, nil)
			ahead("nothing here", 0, 0)
			held.set(all, all)
			tries := 0
			if info.KeyframesSource == core.KeyframeIndexMP4STSS {
				tries = previewTestSlots // its setup comes from the probe; the others read theirs first
			}
			ahead("all thrown out after the look", tries, 0)
			held.set([]mp4Range{{0, head}, {third, third + 60}}, nil)
			ahead("the start of a frame", 0, 0)
			held.set([]mp4Range{{0, head}, {third, fourth}}, []mp4Range{{third + 60, third + 61}})
			ahead("thrown out after the look", 1, 0)
			held.set(all, nil)
			got := ahead("all here", previewTestSlots, previewTestSlots)

			asked := transcode.NewThumbnails(options)
			defer asked.Close()
			for slot, want := range previewCells(t, asked, "asked", input, info, false) {
				if !bytes.Equal(got[slot], want) {
					t.Errorf("slot %d is another picture than somebody gets who asks", slot)
				}
			}
			// What was missing above does not send asked frames to a seek in
			// the container: one read each, and one more for a wrong guess.
			reads := slices.DeleteFunc(held.take(), func(r mp4Range) bool { return r.start < head })
			if len(reads) < previewTestSlots || len(reads) > previewTestSlots+1 {
				t.Errorf("asked frames took the reads %v", reads)
			}
		})
	}
}

// waitQuiet waits until the start of playback has read what it wants.
func waitQuiet(t *testing.T, src *heldReadSource) {
	t.Helper()
	for quiet := 0; quiet < 10; quiet++ {
		if len(src.take()) != 0 {
			quiet = 0
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The link of a held MP4 sample has nothing but that sample behind it.
func TestHeldSampleHasNoWayToTheSource(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := previewFixture(t, ffmpeg, "a.mp4", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0", "-movflags", "+faststart")
	var held *heldReadSource
	h, _, info, input := playPreviewFixture(t, ffmpeg, file, 0, func(src *previewReadSource) core.MediaSource {
		held = &heldReadSource{previewReadSource: src}
		return held
	})
	waitQuiet(t, held)
	held.set([]mp4Range{{0, int64(len(file))}}, nil)
	link, done, err := h.m.HeldPreviewInput(t.Context(), input, 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	sample := info.Keyframes[2]
	get := func(from, to int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, link, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusPartialContent {
			return nil, errors.New(resp.Status)
		}
		return io.ReadAll(resp.Body)
	}
	from, to := sample.Offset, sample.Offset+int64(sample.SampleSize)
	if got, err := get(from, to); err != nil || !bytes.Equal(got, file[from:to]) {
		t.Errorf("the sample: %d bytes, %v", len(got), err)
	}
	for _, r := range []mp4Range{{0, 100}, {from - 1, to}, {from, to + 1}, {to, to + 100}} {
		if got, err := get(r.start, r.end); err == nil {
			t.Errorf("%v gave %d bytes", r, len(got))
		}
	}
	if asked := held.take(); len(asked) != 0 {
		t.Errorf("asked the source for %v", asked)
	}
}

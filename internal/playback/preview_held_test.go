package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// heldReadSource is a remote title of which some ranges are here. Each read
// of any other kind counts as one that asks the service.
type heldReadSource struct {
	*previewReadSource
	here     []mp4Range // what the look finds, sorted
	gone     []mp4Range // of that, thrown out before the read
	asked    []mp4Range
	parts    int         // goes up when more gets here
	fromHere []mp4Range  // reads of what is here
	damaged  io.ReaderAt // what is here instead of the file
	reading  func(off int64)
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

func (s *heldReadSource) HeldParts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parts
}

func (s *heldReadSource) ReadHeldAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if s.reading != nil {
		s.reading(off)
	}
	n := s.HeldFrom(off, int64(len(p)))
	s.mu.Lock()
	s.fromHere = append(s.fromHere, mp4Range{off, off + int64(len(p))})
	for _, r := range s.gone {
		if r.start < off+n && r.end > off {
			n = max(0, r.start-off)
		}
	}
	var from io.ReaderAt = s.previewReadSource
	if s.damaged != nil {
		from = s.damaged
	}
	s.mu.Unlock()
	got, err := from.ReadAt(p[:n], off)
	if n < int64(len(p)) && (err == nil || err == io.EOF) {
		err = core.ErrNotAvailable
	}
	return got, err
}

func (s *heldReadSource) set(here, gone []mp4Range) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.here, s.gone, s.asked, s.fromHere = here, gone, nil, nil
	s.parts++
}

func (s *heldReadSource) damage(file io.ReaderAt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.damaged = file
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
	large := []string{"-f", "lavfi", "-i", "testsrc2=size=2560x1440:rate=1:duration=10"} // the way of 4K
	x265 := []string{"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc",
		"-x265-params", "log-level=error:keyint=2:min-keyint=2:scenecut=0:hdr10=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400"}
	fragments := []string{"-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "2000000"}
	for _, c := range []struct {
		name, file string
		args       []string
		start      time.Duration
	}{
		{"Matroska", "a.mkv", x264, 0},
		{"Matroska from five seconds on", "a.mkv", slices.Concat(x264, []string{"-output_ts_offset", "5"}), 5 * time.Second},
		{"WebM", "a.webm", []string{"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-g", "4", "-keyint_min", "4"}, 0},
		{"Matroska, large HDR", "hdr.mkv", x265, 0},
		{"MP4, large HDR", "hdr.mp4", slices.Concat(x265, []string{"-tag:v", "hvc1", "-movflags", "+faststart"}), 0},
		{"MP4", "a.mp4", slices.Concat(x264, []string{"-movflags", "+faststart"}), 0},
		{"MP4 from five seconds on", "a.mp4", slices.Concat(x264, []string{"-output_ts_offset", "5", "-movflags", "+faststart"}), 5 * time.Second},
		{"MP4 in fragments", "a.mp4", slices.Concat(x264, fragments), 0},
		{"MP4 in fragments from one second on", "a.mp4", slices.Concat(x264, fragments), time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			pictures := video
			if strings.HasPrefix(c.file, "hdr") {
				pictures = large
			}
			file := previewFixture(t, ffmpeg, c.file, slices.Concat(pictures, c.args)...)
			if !strings.HasSuffix(c.file, ".mp4") {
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
			options := transcode.ThumbOptions{FFmpeg: ffmpeg, CacheDir: t.TempDir(), OnDemand: true, Interval: 2 * time.Second, Logger: slog.New(slog.DiscardHandler),
				PreviewInput: h.m.PreviewInput, IndexedPreviewInput: h.m.IndexedPreviewInput,
				Ahead: transcode.PreviewAhead{Spacing: 2 * time.Second, Held: h.m.HeldPreviews, HeldParts: h.m.HeldParts,
					MayWork: func(*core.StreamInfo) bool { return true }}}

			opened, through := atomic.Int32{}, make(chan struct{}, 1)
			options.Ahead.Idle = func() {
				select {
				case through <- struct{}{}:
				default:
				}
			}
			options.Ahead.HeldInput = func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
				opened.Add(1)
				return h.m.HeldPreviewInput(ctx, input, at)
			}
			ahead := func(release string, tries, pictures int) [][]byte {
				t.Helper()
				opened.Store(0)
				thumbs := transcode.NewThumbnails(options)
				thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: release, InputURL: input, Info: info})
				select {
				case <-through:
				case <-time.After(5 * time.Minute):
					t.Fatalf("%s: the worker does not come to an end", release)
				}
				_ = thumbs.Close()
				select {
				case <-through:
				default:
				}
				snapshot, _ := thumbs.TrickplaySheetSnapshot(release, info.Duration, 0, previewTestSlots)
				got := 0
				for slot, cell := range snapshot.Cells {
					// A sheet fills its gaps with the picture of the minute.
					if len(cell) != 0 && (slot == 0 || !bytes.Equal(cell, snapshot.Cells[0])) {
						got++
					}
				}
				if n := int(opened.Load()); got != pictures || n != tries || got == previewTestSlots && snapshot.Fallback {
					t.Errorf("%s: %d pictures from %d tries, want %d from %d", release, got, n, pictures, tries)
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
			ahead("all thrown out after the look", 4, 0) // then the title is given up
			held.set([]mp4Range{{0, head}, {third, third + 60}}, nil)
			ahead("the start of a frame", 0, 0)
			held.set([]mp4Range{{0, head}, {third, fourth}}, []mp4Range{{third + 60, third + 61}})
			ahead("thrown out after the look", 1, 0)
			held.set(all, nil)
			got := ahead("all here", previewTestSlots, previewTestSlots)
			if c.file != "a.webm" { // VP9 cannot tell
				broken := slices.Clone(file)
				rand.New(rand.NewPCG(1, 2)).Shuffle(int(fourth-third)/2, func(i, j int) {
					i, j = int(third)+300+i, int(third)+300+j
					broken[i], broken[j] = broken[j], broken[i]
				})
				held.damage(bytes.NewReader(broken))
				ahead("one damaged", previewTestSlots, previewTestSlots-1)
				held.damage(nil)
			}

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

// What frames ahead of time look like says nothing about the frames somebody
// asks for: they all come from around the viewer. And a look at what is here
// reads nothing.
func TestHeldPreviewsTeachNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := rearrangeMatroska(t, previewFixture(t, ffmpeg, "a.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0"), 0, false)
	open := func(t *testing.T, file []byte) (*harness, *heldReadSource, core.MediaInfo, string, *generation) {
		var held *heldReadSource
		h, _, info, input := playPreviewFixture(t, ffmpeg, file, 0, func(src *previewReadSource) core.MediaSource {
			held = &heldReadSource{previewReadSource: src}
			return held
		})
		return h, held, info, input, h.m.generationFor(input)
	}
	all := []mp4Range{{0, int64(len(file))}}

	t.Run("frames that work", func(t *testing.T) {
		h, held, info, input, g := open(t, file)
		held.set(all, nil)
		look, busy := h.m.HeldPreviews(input)
		if look == nil || busy {
			t.Fatalf("nothing is here, busy %v", busy)
		}
		for slot := range previewTestSlots {
			if at := time.Duration(slot) * 2 * time.Second; !look(at) {
				t.Errorf("%s is not here", at)
			}
		}
		if len(held.fromHere) != 0 {
			t.Errorf("a look read %v", held.fromHere)
		}
		for slot := range previewTestSlots {
			_, done, err := h.m.HeldPreviewInput(t.Context(), input, time.Duration(slot)*2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			done()
		}
		if guess := g.preview.guess(); guess != previewSpanFirst {
			t.Errorf("the first read for somebody who asks went to %d bytes", guess)
		}
		frames := slices.DeleteFunc(slices.Clone(held.fromHere), func(r mp4Range) bool { return r.start < info.Keyframes[0].Offset })
		if len(frames) != previewTestSlots || len(held.fromHere) != previewTestSlots+1 {
			t.Errorf("reads %v, want the setup and one for each frame", held.fromHere)
		}
	})

	t.Run("frames that cannot be taken out", func(t *testing.T) {
		broken := slices.Clone(file)
		h, held, info, input, g := open(t, file)
		for _, key := range info.Keyframes {
			copy(broken[key.Offset+12:], bytes.Repeat([]byte{0xff}, 40))
		}
		held.damage(bytes.NewReader(broken))
		held.set(all, nil)
		for slot := range previewTestSlots {
			if _, _, err := h.m.HeldPreviewInput(t.Context(), input, time.Duration(slot)*2*time.Second); err == nil {
				t.Fatal("a broken frame gave a clip")
			}
		}
		if g.preview.isOdd() {
			t.Error("frames nobody asked for left the title to container seeks")
		}
	})

	t.Run("beside one that somebody asked for", func(t *testing.T) {
		h, held, _, input, g := open(t, file)
		held.set(all, nil)
		g.preview.headMu.Lock()
		if look, busy := h.m.HeldPreviews(input); look != nil || !busy {
			t.Errorf("a look while the setup is being read: %v, busy %v", look != nil, busy)
		}
		g.preview.headMu.Unlock()
		if look, busy := h.m.HeldPreviews(input); look == nil || busy {
			t.Errorf("a look afterwards: %v, busy %v", look != nil, busy)
		}
	})

	t.Run("somebody asks while one is read from here", func(t *testing.T) {
		h, held, info, input, g := open(t, file)
		held.set(all, nil)
		asked := 0
		held.reading = func(off int64) {
			if off < info.Keyframes[0].Offset {
				return // the setup, which both need
			}
			asked++
			if !g.preview.headMu.TryLock() {
				t.Error("a read of a frame ahead of time keeps the setup to itself")
				return
			}
			g.preview.headMu.Unlock()
			_, done, err := h.m.IndexedPreviewInput(t.Context(), input, 4*time.Second)
			if err != nil {
				t.Errorf("the asked frame: %v", err)
				return
			}
			done()
		}
		_, done, err := h.m.HeldPreviewInput(t.Context(), input, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		done()
		if asked != 1 {
			t.Errorf("asked %d times", asked)
		}
	})

	t.Run("setup only partly here", func(t *testing.T) {
		h, held, info, input, _ := open(t, file)
		first := info.Keyframes[0].Offset
		held.set([]mp4Range{{0, first - 1}, {first, int64(len(file))}}, nil)
		for range 3 {
			if look, busy := h.m.HeldPreviews(input); busy || look != nil && look(4*time.Second) {
				t.Errorf("a frame without its setup counts as here, busy %v", busy)
			}
		}
		if len(held.fromHere) != 0 {
			t.Errorf("read %v of a setup that is not whole", held.fromHere)
		}
	})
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

func TestHeldPreviewFrameLength(t *testing.T) {
	for _, size := range []int{3 * (1 << 20) / 10, 3 << 19, 5 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			frame := testCluster(0, testSimpleBlock(testVideo, 0, testKey, size))
			file := make([]byte, 8<<20)
			const off = 4096
			copy(file[off:], frame)
			src := &heldReadSource{previewReadSource: &previewReadSource{Reader: bytes.NewReader(file)}}
			m, s, _ := previewTestPlay(time.Unix(10000, 0))
			g := s.cur
			g.src = src
			g.setIndex([]IndexPoint{{Offset: off}}, core.KeyframeIndexMKVCues)
			head, err := parseMatroskaPreviewHead(testPreviewHead(), indexedHeaderLimit)
			if err != nil {
				t.Fatal(err)
			}
			g.preview.head.Store(head)
			// With the whole span here, read only the prefix and any
			// necessary tail. Then start over with just the prefix.
			src.set([]mp4Range{{0, int64(len(file))}}, nil)
			if _, done, err := m.HeldPreviewInput(t.Context(), previewTestInput, 0); err != nil {
				t.Fatal(err)
			} else {
				done()
			}
			want := []mp4Range{{off, off + previewSpanFirst}}
			if size > previewSpanFirst {
				want = append(want, mp4Range{off + previewSpanFirst, off + int64(len(frame))})
			}
			if !slices.Equal(src.fromHere, want) {
				t.Fatalf("read %v, want %v", src.fromHere, want)
			}
			g.preview.held = nil
			src.set([]mp4Range{{0, off + previewSpanFirst}}, nil)
			held, _ := m.HeldPreviews(previewTestInput)
			if held == nil || !held(0) {
				t.Fatal("first MiB did not admit a look")
			}
			read := func() error {
				_, closeInput, err := m.HeldPreviewInput(t.Context(), previewTestInput, 0)
				if err == nil {
					closeInput()
				}
				return err
			}
			err = read()
			if size > previewSpanFirst {
				if !errors.Is(err, core.ErrNotAvailable) || held(0) {
					t.Fatalf("short frame: %v, still held %t", err, held(0))
				}
				src.set([]mp4Range{{0, off + int64(len(frame))}}, nil)
				if !held(0) {
					t.Fatal("the rest of the frame is here")
				}
				err = read()
			}
			if err != nil {
				t.Fatal(err)
			}
			end := int64(off)
			for _, r := range src.fromHere {
				if r.start != end {
					t.Fatalf("read overlap or gap %v", src.fromHere)
				}
				end = r.end
			}
			if end != off+int64(max(len(frame), previewSpanFirst)) || len(src.asked) > 0 {
				t.Errorf("held %v, asked %v", src.fromHere, src.asked)
			}
		})
	}
}

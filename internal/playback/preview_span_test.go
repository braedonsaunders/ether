package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/mediaproc"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// previewReadSource is a remote title that notes each read a seek preview
// makes. One such call is one request to a debrid service.
type previewReadSource struct {
	*bytes.Reader
	mu    sync.Mutex
	reads []mp4Range
	cut   func(mp4Range) int // the bytes a read gets before it breaks off, 0 for all
	hold  chan struct{}      // when set, reads report here and then wait for their context
}

func (s *previewReadSource) Name() string      { return "Fixture.mkv" }
func (s *previewReadSource) ReleaseID() string { return "track-source" }
func (s *previewReadSource) Close() error      { return nil }
func (s *previewReadSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return s.ReadAt(p, off)
}

func (s *previewReadSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	if core.SourceReadOrigin(ctx).Component == "playback.loopback" {
		r := mp4Range{off, off + int64(len(p))}
		s.mu.Lock()
		s.reads = append(s.reads, r)
		cut := 0
		if s.cut != nil {
			cut = s.cut(r)
		}
		hold := s.hold
		s.mu.Unlock()
		if hold != nil {
			hold <- struct{}{}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		if cut > 0 {
			n, _ := s.ReadAtContext(ctx, p[:min(cut, len(p))], off)
			return n, core.ErrSourceUnavailable
		}
	}
	return s.ReadAtContext(ctx, p, off)
}

// take returns the reads since the last call, without those of the headers.
func (s *previewReadSource) take(first int64) (frames, headers []mp4Range) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reads {
		if r.start < first {
			headers = append(headers, r)
		} else {
			frames = append(frames, r)
		}
	}
	s.reads = nil
	return frames, headers
}

type previewReadEngine struct{ src core.MediaSource }

func (e previewReadEngine) Open(context.Context, string, []byte) (core.MediaSource, error) {
	return e.src, nil
}
func (previewReadEngine) Prefetch(context.Context, string, []byte, int64, int64) error { return nil }

func testEBML(id uint32, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	out := bytes.TrimLeft(binary.BigEndian.AppendUint32(nil, id), "\x00")
	return append(binary.BigEndian.AppendUint64(out, 1<<56|uint64(len(body))), body...)
}

func testEBMLUint(id uint32, v uint64) []byte {
	return testEBML(id, binary.BigEndian.AppendUint64(nil, v))
}

// rearrangeMatroska writes a Matroska file again with its cues in front, so
// that the last cluster ends the file. Each cluster starts offset bytes into
// a block of the debrid cache when offset is set, and with audioFirst its
// audio stands before its pictures.
func rearrangeMatroska(t *testing.T, file []byte, offset int64, audioFirst bool) []byte {
	t.Helper()
	top, err := ebmlChildren(file)
	if err != nil || len(top) < 2 {
		t.Fatalf("fixture has no segment: %v", err)
	}
	segment, err := ebmlChildren(top[1].b)
	if err != nil {
		t.Fatal(err)
	}
	var info, tracks []byte
	var clusters [][]byte
	var stamps []uint64
	var cued []bool // a long picture run spreads over several clusters
	for _, e := range segment {
		switch e.id {
		case ebmlIDInfo:
			info = testEBML(ebmlIDInfo, e.b)
		case ebmlIDTracks:
			tracks = testEBML(ebmlIDTracks, e.b)
		case ebmlIDCluster:
			fields, err := ebmlChildren(e.b)
			if err != nil {
				t.Fatal(err)
			}
			var stamp uint64
			var audio, video [][]byte
			key := false
			for _, f := range fields {
				if f.id == 0xe7 {
					stamp = ebmlUint(f.b)
				}
				if f.id != 0xa3 && f.id != 0xa0 {
					continue
				}
				block := f.b
				if f.id == 0xa0 {
					group, _ := ebmlChildren(f.b)
					block = group[0].b
				}
				if audioFirst && block[0] == 0x82 {
					audio = append(audio, testEBML(uint32(f.id), f.b))
				} else {
					video = append(video, testEBML(uint32(f.id), f.b))
					key = key || block[0] == 0x81 && f.id == 0xa3 && block[3]&testKey != 0
				}
			}
			parts := slices.Concat([][]byte{testEBMLUint(0xe7, stamp)}, audio, video)
			clusters = append(clusters, testEBML(ebmlIDCluster, parts...))
			stamps = append(stamps, stamp)
			cued = append(cued, key)
		}
	}
	head := testEBML(0x1a45dfa3, top[0].b)
	build := func(places []uint64) ([]byte, []uint64) {
		var points []byte
		for i, stamp := range stamps {
			if !cued[i] {
				continue
			}
			points = append(points, testEBML(0xbb, testEBMLUint(0xb3, stamp),
				testEBML(0xb7, testEBMLUint(0xf7, 1), testEBMLUint(0xf1, places[i])))...)
		}
		body := slices.Concat(info, tracks, testEBML(ebmlIDCues, points))
		at := make([]uint64, len(clusters))
		for i, c := range clusters {
			if offset > 0 {
				const block = firstReadAlign
				here := int64(len(head) + 12 + len(body) + 9)
				body = append(body, testEBML(0xec, make([]byte, ((offset-here)%block+block)%block))...)
			}
			at[i] = uint64(len(body))
			body = append(body, c...)
		}
		return slices.Concat(head, testEBML(ebmlIDSegment, body)), at
	}
	_, places := build(make([]uint64, len(clusters)))
	out, _ := build(places)
	return out
}

func previewFixture(t *testing.T, ffmpeg, name string, args ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	all := slices.Concat([]string{"-nostdin", "-v", "error", "-y"}, args, []string{"-threads", "2", path})
	if out, err := mediaproc.CommandContext(t.Context(), 2*time.Minute, ffmpeg, all...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s: %v: %s", name, err, out)
	}
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

const previewTestSlots = 5

// playPreviewFixture starts a play of file from a remote source. start is
// what FFprobe finds and the native probe leaves open.
func playPreviewFixture(t *testing.T, ffmpeg string, file []byte, start time.Duration, wrap ...func(*previewReadSource) core.MediaSource) (h *harness, src *previewReadSource, info core.MediaInfo, input string) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	tc, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffprobe, HWAccel: "none", TempDir: t.TempDir()}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	src = &previewReadSource{Reader: bytes.NewReader(file)}
	var opened core.MediaSource = src
	for _, w := range wrap {
		opened = w(src)
	}
	h = newHarness(t, nil, []string{"track-source"}, func(h *harness, o *Options) {
		h.testEngine, h.testTranscode = previewReadEngine{opened}, tc
		h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			info, err := transcode.ProbeSource(ctx, src, src.Size())
			if err == nil && start != 0 {
				info.FormatStartTime = &start
			}
			return info, err
		}
		o.ChunkSize = 1 << 20
	})
	ps := h.prepare(owner, movieKey, "previews")
	g := h.m.lookup(ps.ID).current()
	select {
	case <-g.indexReady:
	case <-time.After(30 * time.Second):
		t.Fatal("no container index")
	}
	return h, src, g.infoSnapshot(), h.m.InputURL(ps.ID)
}

// previewCells asks for the title's pictures as an app does.
func previewCells(t *testing.T, thumbs *transcode.Thumbnails, release, input string, info core.MediaInfo, early bool) [][]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	thumbs.RequestTrickplay(ctx, core.TrickplaySource{ReleaseID: release, InputURL: input, Info: info,
		Request: &core.TrickplayRequest{EarlyFrame: early, Slots: previewTestSlots}})
	for {
		snapshot, _ := thumbs.TrickplaySheetSnapshot(release, info.Duration, 0, previewTestSlots)
		if !snapshot.State.Generating {
			for i, cell := range snapshot.Cells {
				if len(cell) == 0 {
					t.Errorf("%s: no picture for slot %d", release, i)
				}
			}
			return snapshot.Cells
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v", release, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// Every debrid request takes a second or more to answer, so a seek preview
// asks the title's source for each frame once. Only a frame longer than the
// title's frames so far takes a second read. The pictures are the ones that
// FFmpeg's own seek in the container gives.
func TestSeekPreviewReadsEachFrameOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	// Ten seconds with a keyframe every two.
	source := func(size, filter string) []string {
		return []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=2:duration=10" + filter}
	}
	x264 := []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2"}
	x265 := []string{"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x265-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2:log-level=error"}
	noise := ",noise=alls=100:allf=t"
	small, large := source("320x180", ""), append(source("1920x1080", noise), "-qp", "14")
	audio := []string{"-f", "lavfi", "-i", "anoisesrc=sample_rate=96000:duration=10", "-map", "0:v", "-map", "1:a", "-c:a", "pcm_s24le", "-ac", "2"}
	late := []string{"-output_ts_offset", "5"}
	fragments := []string{"-movflags", "+empty_moov+default_base_moof+global_sidx", "-frag_duration", "2000000"}

	for _, c := range []struct {
		name       string
		file       string
		args       []string
		offset     int64 // of each cluster in a block of the debrid cache
		audioFirst bool
		source     core.KeyframeIndexSource
		again      int           // frames that a first read may miss
		sheetToo   bool          // read the frames of an early sheet too
		start      time.Duration // of the container's times
	}{
		{name: "Matroska, small keyframes", file: "a.mkv", args: slices.Concat(small, x264), source: core.KeyframeIndexMKVCues, sheetToo: true},
		{name: "Matroska, small keyframes over a block boundary", file: "a.mkv", args: slices.Concat(small, x264), offset: firstReadAlign - 100, source: core.KeyframeIndexMKVCues},
		{name: "Matroska, audio in front of the picture", file: "a.mkv", args: slices.Concat(small, audio, x264), audioFirst: true, source: core.KeyframeIndexMKVCues, again: 2, sheetToo: true},
		{name: "Matroska, large keyframes", file: "a.mkv", args: slices.Concat(large, x264), source: core.KeyframeIndexMKVCues, again: 1, sheetToo: true},
		{name: "Matroska, UHD", file: "a.mkv", args: slices.Concat(source("3840x2160", ""), x264), source: core.KeyframeIndexMKVCues},
		{name: "Matroska, HEVC", file: "a.mkv", args: slices.Concat(small, x265), source: core.KeyframeIndexMKVCues, sheetToo: true},
		{name: "WebM, VP9", file: "a.webm", args: slices.Concat(small, []string{"-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-g", "4", "-keyint_min", "4"}), source: core.KeyframeIndexMKVCues, sheetToo: true},
		{name: "MP4, small keyframes", file: "a.mp4", args: slices.Concat(small, x264, []string{"-movflags", "+faststart"}), source: core.KeyframeIndexMP4STSS, sheetToo: true},
		{name: "MP4, large keyframes", file: "a.mp4", args: slices.Concat(large, x264, []string{"-movflags", "+faststart"}), source: core.KeyframeIndexMP4STSS, sheetToo: true},
		{name: "MP4 in fragments, small keyframes", file: "a.mp4", args: slices.Concat(small, x264, fragments), source: core.KeyframeIndexMP4SIDX, sheetToo: true},
		{name: "Matroska from five seconds on", file: "a.mkv", args: slices.Concat(small, x264, late), source: core.KeyframeIndexMKVCues, sheetToo: true, start: 5 * time.Second},
		{name: "MP4 from five seconds on", file: "a.mp4", args: slices.Concat(small, x264, late, []string{"-movflags", "+faststart"}), source: core.KeyframeIndexMP4STSS, sheetToo: true, start: 5 * time.Second},
		{name: "MP4 in fragments from one second on", file: "a.mp4", args: slices.Concat(small, x264, fragments), source: core.KeyframeIndexMP4SIDX, sheetToo: true, start: time.Second},
		{name: "MP4 in fragments, large keyframes", file: "a.mp4", args: slices.Concat(large, x264, fragments), source: core.KeyframeIndexMP4SIDX, again: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := previewFixture(t, ffmpeg, c.file, c.args...)
			if c.source == core.KeyframeIndexMKVCues {
				file = rearrangeMatroska(t, file, c.offset, c.audioFirst)
			}
			h, src, info, input := playPreviewFixture(t, ffmpeg, file, c.start)
			if info.KeyframesSource != c.source || len(info.Keyframes) != previewTestSlots {
				t.Fatalf("index %q with %d keyframes", info.KeyframesSource, len(info.Keyframes))
			}
			first := info.Keyframes[0].Offset
			log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
			options := transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, Logger: log,
				SeekSheetTimeout: 25 * time.Second, PreviewInput: h.m.PreviewInput, IndexedPreviewInput: h.m.IndexedPreviewInput}
			thumbs := transcode.NewThumbnails(options)
			defer thumbs.Close()
			check := func(what string, again int) {
				frames, headers := src.take(first)
				t.Logf("%s: frame reads %v, header reads %v", what, frames, headers)
				if len(frames) < previewTestSlots || len(frames) > previewTestSlots+again {
					t.Errorf("%s: %d reads of the source for %d frames", what, len(frames), previewTestSlots)
				}
				if len(headers) > 1 {
					t.Errorf("%s: %d reads of the container header", what, len(headers))
				}
			}

			src.take(first)
			got := previewCells(t, thumbs, "once", input, info, false)
			check("previews", c.again)

			// The same pictures through FFmpeg's own seek in the container, which
			// needs the whole file: the read limit of a preview cuts off the
			// longest frames there.
			options.PreviewInput, options.IndexedPreviewInput = nil, nil
			seeking := transcode.NewThumbnails(options)
			defer seeking.Close()
			want := previewCells(t, seeking, "seeking", input, info, false)
			for i := range want {
				if !bytes.Equal(got[i], want[i]) {
					t.Errorf("slot %d is not the picture of a container seek", i)
				}
			}
			if !c.sheetToo {
				return
			}
			wantSheet := previewCells(t, seeking, "seeking sheet", input, info, true)
			// A play that starts with a sheet: its four workers know nothing
			// about the title yet, so each can guess too short once.
			h, src, info, input = playPreviewFixture(t, ffmpeg, file, c.start)
			options.PreviewInput, options.IndexedPreviewInput = h.m.PreviewInput, h.m.IndexedPreviewInput
			cold := transcode.NewThumbnails(options)
			defer cold.Close()
			src.take(first)
			gotSheet := previewCells(t, cold, "sheet", input, info, true)
			check("sheet", min(4, 4*c.again))
			for i := range wantSheet {
				if !bytes.Equal(gotSheet[i], wantSheet[i]) {
					t.Errorf("sheet cell %d is not the picture of a container seek", i)
				}
			}
		})
	}
}

// A frame that cannot be read on its own comes from a seek in the container,
// and does not take the others of its batch with it.
func TestSeekPreviewFallsBackToContainerSeek(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := rearrangeMatroska(t, previewFixture(t, ffmpeg, "a.mkv", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=2:duration=10,noise=alls=60:allf=t",
		"-qp", "26", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2"), 0, false)
	h, src, info, input := playPreviewFixture(t, ffmpeg, file, 0)
	cells := func(name string, indexed func(context.Context, string, time.Duration) (string, func(), error)) [][]byte {
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second,
			Logger: slog.New(slog.DiscardHandler), PreviewInput: h.m.PreviewInput, IndexedPreviewInput: indexed})
		defer thumbs.Close()
		return previewCells(t, thumbs, name, input, info, false)
	}
	want := cells("seeking", nil)
	first := info.Keyframes[0].Offset
	src.take(first)
	got := cells("one refused", func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
		if at == 4*time.Second {
			return "", nil, core.ErrNotAvailable
		}
		return h.m.IndexedPreviewInput(ctx, input, at)
	})
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Error("a refused frame changed the pictures")
	}
	// FFmpeg's seek goes on in steps of its own, so a read that starts at a
	// frame is the read of that frame.
	refused := mp4Range{info.Keyframes[2].Offset, info.Keyframes[3].Offset}
	othersOnce := func(what string) {
		frames, _ := src.take(first)
		t.Logf("%s: reads %v", what, frames)
		for i, key := range info.Keyframes {
			reads := 0
			for _, r := range frames {
				if r.start == key.Offset {
					reads++
				}
			}
			if i != 2 && reads != 1 {
				t.Errorf("%s: frame %d was read %d times", what, i, reads)
			}
		}
	}
	othersOnce("one refused")
	// A read that breaks off is given up: one container seek takes its place,
	// whether that works or not.
	for _, always := range []bool{false, true} {
		asked, cuts := 0, 0
		src.mu.Lock()
		src.cut = func(r mp4Range) int {
			if r.end <= refused.start || r.start >= refused.end || cuts > 0 && !always {
				return 0
			}
			cuts++
			return 1000
		}
		src.mu.Unlock()
		got := cells(fmt.Sprintf("cut always %v", always), func(ctx context.Context, input string, at time.Duration) (string, func(), error) {
			if at == 4*time.Second {
				asked++
			}
			return h.m.IndexedPreviewInput(ctx, input, at)
		})
		src.mu.Lock()
		src.cut = nil
		src.mu.Unlock()
		othersOnce(fmt.Sprintf("cut always %v", always))
		if asked != 1 || cuts == 0 {
			t.Errorf("cut always %v: the frame was tried %d times, %d reads cut", always, asked, cuts)
		}
		for i := range want {
			if (i != 2 || !always) && !bytes.Equal(got[i], want[i]) {
				t.Errorf("cut always %v: slot %d has another picture", always, i)
			}
		}
	}
	src.take(first)
	broken := cells("broken clips", func(ctx context.Context, input string, _ time.Duration) (string, func(), error) {
		return h.m.newPreviewInput(ctx, input, []byte("not a video"))
	})
	if !slices.EqualFunc(broken, want, bytes.Equal) {
		t.Error("a clip that cannot be copied lost its picture")
	}
}

// headerlessRunner is an FFmpeg that cannot copy a clip without looking for
// its streams first.
type headerlessRunner struct {
	transcode.ExecRunner
	refused atomic.Int64
}

func (r *headerlessRunner) Run(ctx context.Context, c transcode.Command) error {
	if slices.Contains(c.Args, "-seekable") && slices.Contains(c.Args, "-nofind_stream_info") {
		r.refused.Add(1)
		return errors.New("no streams")
	}
	return r.ExecRunner.Run(ctx, c)
}

// A clip that needs stream discovery gets it in memory, not from the source.
func TestSeekPreviewClipKeepsItsReadForDiscovery(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	h, src, info, input := playPreviewFixture(t, ffmpeg, smallMatroska(t, ffmpeg), 0)
	for _, early := range []bool{false, true} {
		runner := &headerlessRunner{}
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, SeekSheetTimeout: 25 * time.Second,
			Runner: runner, Logger: slog.New(slog.DiscardHandler), PreviewInput: h.m.PreviewInput, IndexedPreviewInput: h.m.IndexedPreviewInput})
		defer thumbs.Close()
		src.take(0)
		previewCells(t, thumbs, fmt.Sprintf("early %v", early), input, info, early)
		frames, _ := src.take(info.Keyframes[0].Offset)
		if runner.refused.Load() == 0 || len(frames) != previewTestSlots {
			t.Errorf("early %v: %d copies refused, frame reads %v", early, runner.refused.Load(), frames)
		}
	}
}

// Once the source is gone, a preview neither holds on to it nor seeks in it.
func TestSeekPreviewEndsWithItsSource(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	h, src, info, input := playPreviewFixture(t, ffmpeg, smallMatroska(t, ffmpeg), 0)
	for _, early := range []bool{false, true} {
		var gone atomic.Bool
		var opened atomic.Int64
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, SeekSheetTimeout: 25 * time.Second,
			Logger: slog.New(slog.DiscardHandler), PreviewInput: h.m.PreviewInput,
			IndexedPreviewInput: func(context.Context, string, time.Duration) (string, func(), error) {
				opened.Add(1)
				gone.Store(true)
				return "", nil, core.ErrNotAvailable
			}})
		defer thumbs.Close()
		src.take(0)
		release := fmt.Sprintf("early %v", early)
		thumbs.RequestTrickplay(t.Context(), core.TrickplaySource{ReleaseID: release, InputURL: input, Info: info,
			Current: func() bool { return !gone.Load() }, Request: &core.TrickplayRequest{EarlyFrame: early, Slots: previewTestSlots}})
		for {
			snapshot, _ := thumbs.TrickplaySheetSnapshot(release, info.Duration, 0, previewTestSlots)
			if opened.Load() > 0 && !snapshot.State.Generating {
				break
			}
			if t.Context().Err() != nil {
				t.Fatal("the preview does not end")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if frames, headers := src.take(info.Keyframes[0].Offset); len(frames)+len(headers) != 0 {
			t.Errorf("early %v: seeks in a source that is gone: %v, %v", early, headers, frames)
		}
	}

	g := h.m.generationFor(input)
	src.mu.Lock()
	src.hold = make(chan struct{}, 1)
	src.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := h.m.IndexedPreviewInput(ctx, input, 4*time.Second)
		done <- err
	}()
	<-src.hold
	g.retire()
	if err := <-done; !errors.Is(err, context.Canceled) || ctx.Err() != nil {
		t.Errorf("the read of a source that is gone went on: %v", err)
	}
}

func smallMatroska(t *testing.T, ffmpeg string) []byte {
	return rearrangeMatroska(t, previewFixture(t, ffmpeg, "a.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2"), 0, false)
}

// When the packets of an MP4 cannot be read, the container seeks that take
// over have the whole read limit for themselves.
func TestSeekPreviewPacketsLeaveSeeksTheirLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := previewFixture(t, ffmpeg, "a.mp4", "-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=2:duration=10,noise=alls=100:allf=t",
		"-qp", "14", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2", "-movflags", "+faststart")
	h, src, info, input := playPreviewFixture(t, ffmpeg, file, 0)
	for _, early := range []bool{false, true} {
		var mu sync.Mutex
		used := map[string]int64{} // bytes by input
		packets := map[int64]bool{}
		for _, key := range info.Keyframes {
			packets[key.Offset] = true
		}
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, OnDemand: true, Interval: 2 * time.Second, SeekSheetTimeout: 25 * time.Second,
			Logger: slog.New(slog.DiscardHandler), PreviewInput: func(ctx context.Context, input string) (string, func(), error) {
				url, job, release, err := h.m.scopedBackgroundInput(ctx, input, nil, 0, previewReadBudget, false, false, false)
				return url, func() {
					mu.Lock()
					used[url] = previewReadBudget - job.remaining.Load()
					mu.Unlock()
					release()
				}, err
			}})
		defer thumbs.Close()
		// The last byte of each packet is missing.
		src.mu.Lock()
		src.cut = func(r mp4Range) int {
			if !packets[r.start] || r.end-r.start <= 1<<20 {
				return 0
			}
			return int(r.end-r.start) - 1
		}
		src.mu.Unlock()
		cells := previewCells(t, thumbs, fmt.Sprintf("early %v", early), input, info, early)
		src.mu.Lock()
		src.cut = nil
		src.mu.Unlock()
		if err := thumbs.Close(); err != nil {
			t.Fatal(err)
		}
		alone := 0
		for _, n := range used {
			if n > 0 && slices.ContainsFunc(info.Keyframes, func(key core.KeyframePoint) bool { return n == int64(key.SampleSize)-1 }) {
				alone++
			}
		}
		t.Logf("early %v: %d inputs, %d of them for a packet only", early, len(used), alone)
		if want := map[bool]int{false: 1, true: previewTestSlots}[early]; alone != want {
			t.Errorf("early %v: %d inputs read a packet and nothing else, want %d", early, alone, want)
		}
		if len(cells) != previewTestSlots {
			t.Errorf("early %v: %d pictures", early, len(cells))
		}
	}
}

const (
	testKey   = 0x80
	testVideo = 1
	testAudio = 2
)

func testBlock(track byte, ticks int16, flags byte, size int) []byte {
	return slices.Concat([]byte{0x80 | track}, binary.BigEndian.AppendUint16(nil, uint16(ticks)), []byte{flags}, bytes.Repeat([]byte{track}, size))
}

func testSimpleBlock(track byte, ticks int16, flags byte, size int) []byte {
	return testEBML(0xa3, testBlock(track, ticks, flags, size))
}

func testCluster(ticks uint64, blocks ...[]byte) []byte {
	return testEBML(ebmlIDCluster, append([][]byte{testEBMLUint(0xe7, ticks)}, blocks...)...)
}

// testPreviewHead is a Matroska head with an attached font, one picture track
// and one audio track.
func testPreviewHead() []byte {
	track := func(number, kind uint64) []byte {
		return testEBML(0xae, testEBMLUint(0xd7, number), testEBMLUint(0x83, kind))
	}
	return slices.Concat(testEBML(0x1a45dfa3, testEBMLUint(0x4286, 1)), []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		testEBML(ebmlIDInfo, testEBMLUint(0x2ad7b1, 1000000)), testEBML(0x1941a469, make([]byte, 5000)),
		testEBML(ebmlIDTracks, track(testAudio, 2), track(testVideo, 1)))
}

// Whatever part of a cluster or fragment a read brought, the answer is either
// the whole frame or a place further on. A cut frame never passes.
func TestPreviewClipTakesOnlyTheIndexedFrame(t *testing.T) {
	head, err := parseMatroskaPreviewHead(testPreviewHead(), indexedHeaderLimit)
	if err != nil || head == nil {
		t.Fatalf("head: %v", err)
	}
	for cut := range testPreviewHead() {
		if part, err := parseMatroskaPreviewHead(testPreviewHead()[:cut], indexedHeaderLimit); part != nil || err != nil {
			t.Fatalf("head cut at %d: %v, %v", cut, part, err)
		}
	}
	if bytes.Contains(head.raw, make([]byte, 1000)) {
		t.Error("the attachment stayed in the head")
	}
	group := func(ticks int16, size int, more ...[]byte) []byte {
		return testEBML(0xa0, append([][]byte{testEBML(0xa1, testBlock(testVideo, ticks, 0, size)), testEBMLUint(0x9b, 40)}, more...)...)
	}
	want := testSimpleBlock(testVideo, 0, testKey, 300)
	audio := testSimpleBlock(testAudio, 0, testKey, 900)

	for _, c := range []struct {
		name string
		data []byte
		want []byte // the end of the clip, nil when the layout is refused
	}{
		{"first in the cluster", testCluster(5000, want, audio), want},
		{"audio in front", testCluster(5000, audio, audio, want), want},
		{"an earlier picture in the cluster", testCluster(3000, testSimpleBlock(testVideo, 0, testKey, 700), testSimpleBlock(testVideo, 1000, 0, 80), testSimpleBlock(testVideo, 2000, testKey, 300)), want},
		{"before the cluster's own time", testCluster(5100, testSimpleBlock(testVideo, -100, testKey, 300)), want},
		{"in a group", testCluster(5000, audio, group(0, 300)), group(0, 300)},
		{"a group that needs another frame", testCluster(5000, group(0, 80, testEBMLUint(0xfb, 1)), group(40, 300)), group(0, 300)},
		{"cluster without a size", slices.Concat([]byte{0x1f, 0x43, 0xb6, 0x75, 0xff}, testEBMLUint(0xe7, 5000), audio, want), want},
		{"no such picture", testCluster(5000, audio, testSimpleBlock(testVideo, 0, 0, 80)), nil},
		{"next cluster without the picture", slices.Concat([]byte{0x1f, 0x43, 0xb6, 0x75, 0xff}, testEBMLUint(0xe7, 5000), audio, testCluster(7000, want)), nil},
		{"not a cluster", testEBMLUint(0xe7, 5000), nil},
		{"a damaged group", testCluster(5000, testEBML(0xa0, testEBML(0xa1, testBlock(testVideo, 0, 0, 300)), make([]byte, 40))), nil},
		{"a child over the end of its cluster", slices.Concat(testCluster(5000, []byte{0xe7}), []byte{0xff}, want), nil},
		{"a child over the end of its group", slices.Concat(testCluster(5000, testEBML(0xa0, []byte{0xa1})), []byte{0xff}, want), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			clip, need, err := head.clip(c.data, 5*time.Second)
			if c.want == nil {
				if clip != nil || !errors.Is(err, errPreviewLayout) {
					t.Fatalf("got a clip of %d bytes, %v", len(clip), err)
				}
				return
			}
			if err != nil || !bytes.HasPrefix(clip, head.raw) || !bytes.HasSuffix(clip, c.want) {
				t.Fatalf("clip %x, %v", clip, err)
			}
			for cut := range need.end {
				part, more, err := head.clip(c.data[:cut], 5*time.Second)
				if part != nil || err != nil || more.end > need.end || more.exact && more.end != need.end {
					t.Fatalf("cut at %d of %d: clip %v, need %+v, %v", cut, need.end, part != nil, more, err)
				}
			}
		})
	}
}

func testBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), []byte(kind), body)
}

func testWords(v ...uint32) (out []byte) {
	for _, w := range v {
		out = binary.BigEndian.AppendUint32(out, w)
	}
	return out
}

const testMoofOffsets = 0x20000

func testMovie() []byte {
	const nonSync = 0x01010000
	return testBox("moov", testBox("trak", testBox("tkhd", make([]byte, 12), testWords(7), make([]byte, 68)),
		testBox("mdia", testBox("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 13)))),
		testBox("mvex", testBox("trex", testWords(0, 7, 1, 0, 0, nonSync))))
}

// testFragment has its audio in front of the picture.
func testFragment(tfhd uint32) []byte {
	const dataOffset, firstFlags, sizes = 0x1, 0x4, 0x200
	sound := testBox("traf", testBox("tfhd", testWords(testMoofOffsets, 2)), testBox("trun", testWords(dataOffset, 1, 8)))
	picture := func(at uint32) []byte {
		return testBox("traf", testBox("tfhd", testWords(tfhd, 7)), testBox("trun", testWords(dataOffset|firstFlags|sizes, 2, at, 0, 300, 40)))
	}
	moof := len(testBox("moof", sound, picture(0)))
	return slices.Concat(testBox("styp", []byte("msdh")), testBox("moof", sound, picture(uint32(moof+8+200))), testBox("mdat", make([]byte, 700)))
}

func TestPreviewClipFromFragment(t *testing.T) {
	box, movie := testBox, testMovie()
	head, err := parseMP4PreviewHead(slices.Concat(box("ftyp", []byte("iso6")), box("free", make([]byte, 10)), movie), indexedHeaderLimit)
	if err != nil || head == nil {
		t.Fatalf("MP4 head: %v", err)
	}
	data := testFragment(testMoofOffsets)
	clip, need, err := head.clip(data, 0)
	styp := 12
	if err != nil || need.end != int64(len(data)-200) || !bytes.Equal(clip, slices.Concat(box("ftyp", []byte("iso6")), movie, data[styp:need.end])) {
		t.Fatalf("clip of %d bytes, need %+v of %d, %v", len(clip), need, len(data), err)
	}
	for cut := range need.end {
		part, more, err := head.clip(data[:cut], 0)
		if part != nil || err != nil || more.exact && more.end != need.end || !more.exact && more.end > need.end {
			t.Fatalf("cut at %d of %d: clip %v, need %+v, %v", cut, need.end, part != nil, more, err)
		}
	}
	// Offsets that do not count from this fragment would point elsewhere.
	for _, flags := range []uint32{0, 1} {
		if clip, _, err := head.clip(testFragment(flags), 0); clip != nil || !errors.Is(err, errPreviewLayout) {
			t.Errorf("track flags %x: clip of %d bytes, %v", flags, len(clip), err)
		}
	}
}

// checkPreviewBytes takes damaged bytes apart as a head and as a frame.
func checkPreviewBytes(t *testing.T, data []byte) {
	t.Helper()
	for _, parse := range []func([]byte, int64) (*previewHead, error){parseMatroskaPreviewHead, parseMP4PreviewHead} {
		if head, err := parse(data, indexedHeaderLimit); head != nil && (err != nil || head.track == 0 || len(head.raw) == 0) {
			t.Errorf("a head without a picture track: %+v", head)
		}
	}
	for _, head := range []*previewHead{{track: testVideo, scale: 1000000}, {track: 7, mp4: true}} {
		clip, need, err := head.clip(data, 5*time.Second)
		if clip != nil && (err != nil || need.end > int64(len(data)) || len(clip) > len(data)+15) {
			t.Errorf("clip of %d bytes from %d, need %+v, %v", len(clip), len(data), need, err)
		}
	}
}

func previewByteSeeds() [][]byte {
	group := testEBML(0xa0, testEBML(0xa1, testBlock(testVideo, 0, 0, 30)), testEBMLUint(0xfb, 1))
	return [][]byte{
		testPreviewHead()[:200],
		slices.Concat(testEBML(0x1a45dfa3), testEBML(ebmlIDSegment, testEBML(ebmlIDInfo), testEBML(ebmlIDTracks, testEBML(0xae, testEBMLUint(0xd7, 1), testEBMLUint(0x83, 1))))),
		testCluster(5000, testSimpleBlock(testAudio, 0, testKey, 20), group, testSimpleBlock(testVideo, 0, testKey, 30)),
		slices.Concat(testBox("ftyp", []byte("iso6")), testMovie()),
		testFragment(testMoofOffsets),
	}
}

// The bytes come from strangers: whatever is damaged, a preview is refused
// and nothing panics. Every byte of the fixtures is damaged in turn.
func TestPreviewClipFromDamagedBytes(t *testing.T) {
	for _, seed := range previewByteSeeds() {
		seed = append(seed, make([]byte, 16)...)
		for at := range seed {
			data := slices.Clone(seed)
			for _, v := range []byte{0, 1, 2, 0x40, 0x7f, 0x80, 0x81, 0x82, 0xa1, 0xe7, 0xff} {
				data[at] = v
				checkPreviewBytes(t, data)
			}
			checkPreviewBytes(t, seed[:at])
			checkPreviewBytes(t, slices.Concat(seed[:at], bytes.Repeat([]byte{0xff}, 16)))
		}
	}
}

func FuzzPreviewClip(f *testing.F) {
	for _, seed := range previewByteSeeds() {
		f.Add(seed)
	}
	f.Fuzz(checkPreviewBytes)
}

func TestPreviewSpanLearnsFromTitle(t *testing.T) {
	const kb, mb = 1 << 10, 1 << 20
	for _, c := range []struct {
		name  string
		sizes []int64
		want  int64
	}{
		{"nothing seen", nil, mb},
		{"one black frame", []int64{10 * kb}, mb},
		{"one long frame", []int64{2 * mb}, 5 * mb / 2},
		{"small frames", []int64{80 * kb, 80 * kb, 80 * kb, 80 * kb}, 100 * kb},
		{"one long frame among small ones", []int64{80 * kb, 3 * mb, 80 * kb, 80 * kb, 80 * kb}, 100 * kb},
		{"very long frames", []int64{6 * mb, 6 * mb, 6 * mb, 6 * mb}, 4 * mb},
	} {
		var spans previewSpans
		for _, size := range c.sizes {
			spans.note(size)
		}
		if got := spans.guess(); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	var spans previewSpans
	for range previewSpanSamples {
		spans.note(3 * mb)
	}
	for range previewSpanSamples {
		spans.note(80 * kb)
	}
	if got := spans.guess(); got != 100*kb {
		t.Errorf("the start of the title still counts: %d", got)
	}
}

// The reads a frame takes, without a decoder.
func TestPreviewSpanReads(t *testing.T) {
	const kb, mb, block = 1 << 10, 1 << 20, firstReadAlign
	h := newHarness(t, []*fakeRelease{mkv("a", 1<<30, time.Hour)}, nil)
	for _, c := range []struct {
		name    string
		front   int // bytes of audio in front of the picture
		size    int // of the picture
		tail    int // of the cluster after it
		guess   int64
		usenet  bool // no blocks to fill up
		next    bool // another indexed cluster follows
		cut     int  // bytes the first read gets before it breaks off
		reads   int
		missing bool
	}{
		{name: "covered", size: 300 * kb, tail: 6 * mb, reads: 1},
		{name: "longer than expected", size: 2200 * kb, tail: 6 * mb, reads: 2},
		{name: "learned", size: 2200 * kb, tail: 6 * mb, guess: 2300 * kb, reads: 1},
		{name: "up to the next indexed cluster", size: 200 * kb, next: true, reads: 1},
		{name: "end of the file", size: 200 * kb, reads: 1},
		{name: "longer than expected, up to the end of the file", size: 1800 * kb, reads: 2},
		{name: "audio beyond the first read", front: 1700 * kb, size: 300 * kb, tail: 6 * mb, reads: 2},
		{name: "small frames", size: 100 * kb, tail: 6 * mb, guess: 120 * kb, reads: 1},
		{name: "small frames on Usenet", size: 100 * kb, tail: 6 * mb, guess: 120 * kb, usenet: true, reads: 1},
		{name: "longer than expected on Usenet", size: 300 * kb, tail: 6 * mb, guess: 120 * kb, usenet: true, reads: 2},
		{name: "broken off behind the frame", size: 300 * kb, tail: 6 * mb, cut: 400 * kb, reads: 1},
		{name: "broken off inside the frame", size: 300 * kb, tail: 6 * mb, cut: 200 * kb, reads: 1, missing: true},
		{name: "audio beyond the budget", front: 8 * mb, size: 300 * kb, tail: mb, reads: 1, missing: true},
		{name: "longer than the budget", size: 9 * mb, tail: mb, reads: 1, missing: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			blocks := [][]byte{testSimpleBlock(testVideo, 0, testKey, c.size), testSimpleBlock(testAudio, 0, testKey, c.tail)}
			if c.front > 0 {
				blocks = slices.Insert(blocks, 0, testSimpleBlock(testAudio, 0, testKey, c.front))
			}
			head := testPreviewHead()
			file := slices.Concat(head, testCluster(5000, blocks...))
			points := []IndexPoint{{Offset: int64(len(head)), Time: 5 * time.Second}}
			end := int64(len(file))
			if c.next {
				points = append(points, IndexPoint{Offset: end, Time: 7 * time.Second})
				file = append(file, testCluster(7000, testSimpleBlock(testVideo, 0, testKey, 2*mb))...)
			}
			src := &previewReadSource{Reader: bytes.NewReader(file)}
			g := &generation{src: src, sess: &session{}, info: core.MediaInfo{KeyframesSource: core.KeyframeIndexMKVCues}, tmap: TimeMap{Points: points}}
			if !c.usenet {
				g.res = &core.Resolution{NZB: debrid.Payload{}.Encode()}
			}
			for range previewSpanSettled {
				if c.guess > 0 {
					g.preview.note(c.guess)
				}
			}
			src.cut = func(r mp4Range) int {
				if r.start != points[0].Offset {
					return 0
				}
				return c.cut
			}
			clip, err := h.m.previewClip(t.Context(), g, 6*time.Second)
			frames, headers := src.take(points[0].Offset)
			if len(frames) != c.reads || len(headers) != 1 {
				t.Errorf("frame reads %v, header reads %v", frames, headers)
			}
			for i, r := range frames {
				if i > 0 && r.start != frames[i-1].end || r.end > end || !c.usenet && r.end%block != 0 && r.end != end {
					t.Errorf("read %d is %v, cluster ends at %d", i, r, end)
				}
				if c.usenet && i == 0 && r.end-r.start != c.guess*5/4 {
					t.Errorf("read %v for a guess of %d bytes", r, c.guess*5/4)
				}
			}
			if c.missing {
				want := core.ErrNotAvailable
				if c.cut > 0 {
					want = core.ErrSourceUnavailable
				}
				if clip != nil || !errors.Is(err, want) {
					t.Errorf("got a clip of %d bytes, %v", len(clip), err)
				}
			} else if err != nil || !bytes.HasSuffix(clip, testSimpleBlock(testVideo, 0, testKey, c.size)) {
				t.Errorf("clip of %d bytes, %v", len(clip), err)
			}
			if g.preview.isOdd() {
				t.Error("one frame marked the title")
			}
		})
	}
}

// A title this reader cannot take apart costs two tries, not one for each frame.
func TestPreviewWithoutUsableIndex(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("a", 1<<30, time.Hour)}, nil)
	head := testPreviewHead()
	good := slices.Concat(head, testCluster(5000, testSimpleBlock(testVideo, 0, testKey, 900)))
	bad := slices.Concat(head, testCluster(5000, testSimpleBlock(testAudio, 0, testKey, 900)))
	points := []IndexPoint{{Offset: int64(len(head)), Time: 5 * time.Second}}
	open := func(file []byte, source core.KeyframeIndexSource) (*generation, *previewReadSource) {
		src := &previewReadSource{Reader: bytes.NewReader(file)}
		return &generation{src: src, sess: &session{}, info: core.MediaInfo{KeyframesSource: source}, tmap: TimeMap{Points: points}}, src
	}
	reads := func(src *previewReadSource) int {
		frames, headers := src.take(0)
		return len(frames) + len(headers)
	}

	for _, source := range []core.KeyframeIndexSource{"", core.KeyframeIndexMP4STSS} {
		g, src := open(good, source)
		if clip, err := h.m.previewClip(t.Context(), g, 6*time.Second); clip != nil || !errors.Is(err, core.ErrNotAvailable) || reads(src) != 0 {
			t.Errorf("index %q: clip of %d bytes, %v", source, len(clip), err)
		}
	}
	g, src := open(good, core.KeyframeIndexMKVCues)
	if _, err := h.m.previewClip(t.Context(), g, time.Second); !errors.Is(err, core.ErrNotAvailable) || reads(src) != 0 {
		t.Errorf("before the first cue: %v", err)
	}

	g, src = open(bad, core.KeyframeIndexMKVCues)
	for try, want := range []int{2, 1, 0} { // the head, the frame; the frame; nothing
		_, err := h.m.previewClip(t.Context(), g, 6*time.Second)
		if got := reads(src); err == nil || got != want {
			t.Errorf("frame %d of a title without pictures: %d reads, want %d, %v", try+1, got, want, err)
		}
	}

	// One damaged place does not switch the title off.
	g, _ = open(good, core.KeyframeIndexMKVCues)
	g.preview.noteOdd()
	for range previewSpanTries {
		if clip, err := h.m.previewClip(t.Context(), g, 6*time.Second); clip == nil {
			t.Errorf("after one damaged frame: %v", err)
		}
		g.preview.noteOdd()
	}

	// An index from another file.
	g, src = open(good, core.KeyframeIndexMKVCues)
	g.tmap.Points = append(slices.Clone(points), IndexPoint{Offset: int64(len(good)) + 100, Time: 7 * time.Second})
	if _, err := h.m.previewClip(t.Context(), g, 8*time.Second); !errors.Is(err, core.ErrNotAvailable) || reads(src) != 0 {
		t.Errorf("point behind the end of the file: %v", err)
	}

	// The setup that playback has read already is enough.
	far := slices.Concat(head, testEBML(0xec, make([]byte, 3<<20)), good[len(head):])
	places := []IndexPoint{{Offset: int64(len(far) - len(good) + len(head)), Time: 5 * time.Second}}
	g, src = open(far, core.KeyframeIndexMKVCues)
	g.tmap.Points, g.indexedHeader = places, head
	if clip, err := h.m.previewClip(t.Context(), g, 6*time.Second); clip == nil || reads(src) != 1 {
		t.Errorf("with the setup at hand: %v", err)
	}

	// Nothing is read to get past an element that ends beyond the limit.
	fonts := slices.Concat(testEBML(0x1a45dfa3), []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		testEBML(0x1941a469, make([]byte, 9<<20)), good[len(testEBML(0x1a45dfa3, testEBMLUint(0x4286, 1)))+12:])
	g, src = open(fonts, core.KeyframeIndexMKVCues)
	g.tmap.Points = []IndexPoint{{Offset: int64(len(fonts) - len(good) + len(head)), Time: 5 * time.Second}}
	if _, err := h.m.previewClip(t.Context(), g, 6*time.Second); !errors.Is(err, errPreviewLayout) || reads(src) != 1 {
		t.Errorf("attached fonts beyond the limit: %v", err)
	}

	// A scale that is no length of time.
	odd := bytes.Replace(head, testEBMLUint(0x2ad7b1, 1000000), testEBMLUint(0x2ad7b1, 1<<63), 1)
	if got, err := parseMatroskaPreviewHead(odd, indexedHeaderLimit); got != nil || !errors.Is(err, errPreviewLayout) {
		t.Errorf("scale beyond an int64: %v, %v", got, err)
	}

	// A layout nobody has thought of costs the picture, not the server.
	g, _ = open(good, core.KeyframeIndexMKVCues)
	g.preview.head.Store(&previewHead{track: testVideo}) // without a scale the reader divides by zero
	if clip, err := h.m.previewClip(t.Context(), g, 6*time.Second); clip != nil || !errors.Is(err, errPreviewLayout) {
		t.Errorf("panic in the reader: clip of %d bytes, %v", len(clip), err)
	}

	// A viewer who leaves says nothing about the title.
	g, _ = open(bad, core.KeyframeIndexMKVCues)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.m.previewClip(gone, g, 6*time.Second); !errors.Is(err, context.Canceled) || g.preview.isOdd() {
		t.Errorf("cancelled: %v, title marked %v", err, g.preview.isOdd())
	}
}

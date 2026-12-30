package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// After a restart the facts of an MP4 come from the store. It gets the same
// pictures ahead of time as on its first play.
func TestPreviewAheadAfterARestart(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short)")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	file := previewFixture(t, ffmpeg, "a.mp4", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=2:duration=10,noise=alls=40:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-x264-params", "keyint=4:min-keyint=4:scenecut=0:bframes=2")
	tc, err := transcode.New(config.Transcode{FFmpegPath: ffmpeg, FFprobePath: ffmpeg, HWAccel: "none", TempDir: t.TempDir()}, slog.New(slog.DiscardHandler), transcode.WithoutHWDetection())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	held := &heldReadSource{previewReadSource: &previewReadSource{Reader: bytes.NewReader(file)}}
	var probes atomic.Int32
	db, err := store.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	options := func(h *harness, o *Options) {
		h.db, h.dataDir, o.DataDir = db, dir, dir
		h.testEngine, h.testTranscode = previewReadEngine{held}, tc
		h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			probes.Add(1)
			return transcode.ProbeSource(ctx, src, src.Size())
		}
		o.ChunkSize = 1 << 20
	}
	play := func(who *core.User, client string) (*harness, string, core.MediaInfo) {
		h := newHarness(t, nil, []string{"track-source"}, options)
		for i := range h.resolver.candidates {
			h.resolver.candidates[i].Protocol, h.resolver.candidates[i].InfoHash = core.ProtocolTorrent, "0123456789012345678901234567890123456789"
		}
		ps := h.prepare(who, movieKey, client)
		g := h.m.lookup(ps.ID).current()
		<-g.indexReady
		g.fills.Wait()
		return h, h.m.InputURL(ps.ID), g.infoSnapshot()
	}
	h, input, first := play(owner, "first")
	held.set([]mp4Range{{0, int64(len(file))}}, nil)
	pictures := func(h *harness, release, input string, info core.MediaInfo) int {
		idle := make(chan struct{}, 1)
		thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, CacheDir: t.TempDir(), OnDemand: true, Interval: 2 * time.Second, Logger: slog.New(slog.DiscardHandler),
			Ahead: transcode.PreviewAhead{Spacing: 2 * time.Second, Held: h.m.HeldPreviews, HeldParts: h.m.HeldParts, HeldInput: h.m.HeldPreviewInput, Setup: h.m.FindPreviewSetup, MayWork: func(*core.StreamInfo) bool { return true }, Idle: func() {
				select {
				case idle <- struct{}{}:
				default:
				}
			}}})
		thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: release, InputURL: input, Info: info})
		<-idle
		if info.Video().PreviewDecoderConfig == "" {
			// The next report brings what the worker has found.
			thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: release, InputURL: input, Info: h.m.generationFor(input).infoSnapshot(), AvailableUntil: time.Second})
			<-idle
			<-idle // the first can be of the pass before the report
		}
		_ = thumbs.Close()
		sheet, _ := thumbs.TrickplaySheetSnapshot(release, info.Duration, 0, previewTestSlots)
		made := 0
		for _, cell := range sheet.Cells {
			if len(cell) != 0 {
				made++
			}
		}
		return made
	}
	if n := pictures(h, "first", input, first); n != previewTestSlots {
		t.Fatalf("%d pictures on the first play", n)
	}
	if err := h.m.Close(); err != nil {
		t.Fatal(err)
	}
	h, input, second := play(friend, "second")
	if n := probes.Load(); n != 1 {
		t.Fatalf("%d probes, want the second play to use the saved facts", n)
	}
	if second.Video().PreviewDecoderConfig != "" {
		t.Fatal("the saved facts have the setup")
	}
	held.take()
	if n := pictures(h, "second", input, second); n != previewTestSlots {
		t.Errorf("%d pictures on the second play, want %d", n, previewTestSlots)
	}
	if asked := held.take(); len(asked) != 0 {
		t.Errorf("asked the source for %v", asked)
	}
}

func setupBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), kind...), body...)
}

// longBox says that it is size long, and has only these bytes.
func longBox(kind string, size uint64, body ...byte) []byte {
	out := append(append(binary.BigEndian.AppendUint32(nil, 1), kind...), binary.BigEndian.AppendUint64(nil, size)...)
	return append(out, body...)
}

// setupTrack has the ID one, or what id says.
func setupTrack(handler string, stsd []byte, id ...byte) []byte {
	tkhd := make([]byte, 84)
	tkhd[15] = append(id, 1)[0]
	return setupBox("trak", setupBox("tkhd", tkhd), setupBox("mdia", setupBox("mdhd", make([]byte, 24)),
		setupBox("hdlr", make([]byte, 8), []byte(handler), make([]byte, 13)), setupBox("minf", setupBox("stbl", stsd))))
}

// setupStsd has an H.264 track of 320x180.
func setupStsd() []byte {
	sps := []byte{0x67, 0x42, 0xc0, 0x0d, 0xd9, 0x01, 0x41, 0x9f, 0x9f, 0x01, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x42, 0x99, 0x20}
	pps := []byte{0x68, 0xcb, 0x83, 0xcb, 0x20}
	config := append([]byte{1, 0x42, 0xc0, 0x0d, 0xff, 0xe1, 0, byte(len(sps))}, sps...)
	config = append(append(config, 1, 0, byte(len(pps))), pps...)
	entry := make([]byte, 78)
	binary.BigEndian.PutUint16(entry[24:], 320)
	binary.BigEndian.PutUint16(entry[26:], 180)
	return setupBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, setupBox("avc1", entry, setupBox("avcC", config)))
}

// The setup is found wherever the moov stands, with few reads. A broken file
// has none, and costs no more. Whoever reads the play's facts meanwhile sees
// the old or the new ones.
func TestSearchMP4Setup(t *testing.T) {
	ftyp, video, audio := setupBox("ftyp", make([]byte, 16)), setupTrack("vide", setupStsd()), setupTrack("soun", setupBox("stsd", make([]byte, 8)))
	if codec, config := transcode.PreviewDecoderConfig(setupStsd()[8:]); codec != "h264" || config == "" {
		t.Fatalf("the fixture has no setup: %q", codec)
	}
	mdat := setupBox("mdat", make([]byte, 300<<10))
	many := bytes.Repeat(setupBox("free", make([]byte, 70<<10)), 20)
	cover := setupTrack("vide", setupBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, setupBox("jpeg", make([]byte, 78))), 2)
	for _, tc := range []struct {
		name  string
		film  []byte
		found bool
		reads int // most
	}{
		{"behind a cover picture", slices.Concat(ftyp, setupBox("moov", cover, video), mdat), false, 1}, // the index can be the cover's
		{"in front of a cover picture", slices.Concat(ftyp, setupBox("moov", video, cover), mdat), false, 1},
		{"with a cover picture behind the sound", slices.Concat(ftyp, mdat, setupBox("moov", video, audio, cover)), false, 2},
		{"in front of a track that is cut off", slices.Concat(ftyp, setupBox("moov", video, audio, video[:20])), false, 1},
		{"another track's", slices.Concat(ftyp, setupBox("moov", setupTrack("vide", setupStsd(), 2)), mdat), false, 1},
		{"at the start", bytes.Join([][]byte{ftyp, setupBox("moov", audio, video), mdat}, nil), true, 1},
		{"at the end", bytes.Join([][]byte{ftyp, mdat, setupBox("moov", video, audio)}, nil), true, 2},
		{"across the first read", bytes.Join([][]byte{ftyp, setupBox("free", make([]byte, 65400)), setupBox("moov", video), mdat}, nil), true, 2},
		{"with long tables after it", bytes.Join([][]byte{ftyp, setupBox("moov", video, make([]byte, 300<<10))}, nil), true, 2},
		{"behind too much", bytes.Join([][]byte{ftyp, setupBox("moov", setupTrack("soun", setupBox("stsz", make([]byte, 100<<10))), video)}, nil), false, 2},
		{"no video", bytes.Join([][]byte{ftyp, setupBox("moov", audio), mdat}, nil), false, 1},
		{"no moov", bytes.Join([][]byte{ftyp, mdat}, nil), false, 2},
		{"too many boxes", append(many, setupBox("moov", video)...), false, mp4SetupReads},
		{"a moov beyond the end", bytes.Join([][]byte{ftyp, longBox("moov", 1<<40, video...)}, nil), false, 1},
		{"a box beyond the end", bytes.Join([][]byte{ftyp, longBox("mdat", 1<<63-1), setupBox("moov", video)}, nil), false, 1},
		{"a size that overflows", bytes.Join([][]byte{ftyp, longBox("mdat", 1<<64-1), setupBox("moov", video)}, nil), false, 1},
		{"a box without a size", bytes.Join([][]byte{ftyp, {0, 0, 0, 0}, []byte("moov"), video}, nil), false, 1},
		{"a box smaller than its header", bytes.Join([][]byte{ftyp, {0, 0, 0, 3}, []byte("free"), setupBox("moov", video)}, nil), false, 1},
		{"a track inside its own description", bytes.Join([][]byte{ftyp, setupBox("moov", setupTrack("vide", longBox("stsd", 1<<40, video...)))}, nil), false, 1},
		{"cut off", bytes.Join([][]byte{ftyp, setupBox("moov", video)[:200]}, nil), false, 1},
		{"noise", bytes.Repeat([]byte{0, 0, 0, 9}, 50<<10), false, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &generation{}
			g.info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", StreamIdentifier: "1"}, {Type: "audio"}}
			before := g.info
			reading, stop := make(chan struct{}), make(chan struct{})
			go func() { // a conversion starts from the same facts
				defer close(reading)
				for {
					select {
					case <-stop:
						return
					default:
						_ = before.Streams[0].PreviewDecoderConfig + g.infoSnapshot().Video().PreviewDecoderConfig
					}
				}
			}()
			reads, size := 0, int64(len(tc.film))
			err := g.searchMP4Setup(size, func(off, length int64) ([]byte, error) {
				if reads++; length > mp4SetupRead || off+length > size {
					t.Fatalf("read %d bytes at %d of %d", length, off, size)
				}
				return tc.film[off : off+length], nil
			})
			close(stop)
			<-reading
			config := g.infoSnapshot().Video().PreviewDecoderConfig
			if err != nil || (config != "") != tc.found || (g.previewMediaVersion.Load() != 0) != tc.found || before.Streams[0].PreviewDecoderConfig != "" {
				t.Errorf("setup of %d bytes, found %v; %v", len(config), tc.found, err)
			}
			if !g.preview.setup.over.Load() || reads > tc.reads {
				t.Errorf("%d reads, want at most %d", reads, tc.reads)
			}
		})
	}
}

// The index of such a file can be the cover's, wherever the cover stands: a
// film with two edits has none. So the film's setup would go with the bytes of
// a picture.
func TestMP4IndexOfACover(t *testing.T) {
	table := func(kind string, values ...uint32) []byte {
		out := make([]byte, 4)
		for _, v := range values {
			out = binary.BigEndian.AppendUint32(out, v)
		}
		return setupBox(kind, out)
	}
	track := func(entry []byte, id byte, at uint32, more ...[]byte) []byte {
		tkhd := make([]byte, 84)
		tkhd[15] = id
		mdhd := make([]byte, 24)
		binary.BigEndian.PutUint32(mdhd[12:], 1)
		binary.BigEndian.PutUint32(mdhd[16:], 2)
		return setupBox("trak", setupBox("tkhd", tkhd), slices.Concat(more...), setupBox("mdia", setupBox("mdhd", mdhd), setupBox("hdlr", make([]byte, 8), []byte("vide"), make([]byte, 13)),
			setupBox("minf", setupBox("stbl", entry, table("stts", 1, 2, 1), table("stss", 2, 1, 2), table("stsz", 10, 2), table("stsc", 1, 1, 2, 1), table("stco", 1, at)))))
	}
	jpeg := setupBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, setupBox("jpeg", make([]byte, 78)))
	edits := setupBox("edts", table("elst", 2, 1, 0, 0x10000, 1, 1, 0x10000))
	facts := &core.StreamInfo{Codec: "h264"}
	for _, tc := range []struct {
		name  string
		moov  []byte
		at    int64
		found bool
	}{
		{"cover first", slices.Concat(track(jpeg, 1, 1000), track(setupStsd(), 2, 2000)), 1000, false},
		{"film first", slices.Concat(track(setupStsd(), 1, 2000), track(jpeg, 2, 1000)), 2000, false},
		{"film with edits first", slices.Concat(track(setupStsd(), 1, 2000, edits), track(jpeg, 2, 1000)), 1000, false},
		{"no cover", track(setupStsd(), 1, 2000), 2000, true},
	} {
		points, source, err := mp4MoovIndex(tc.moov, 10000)
		if err != nil || source != core.KeyframeIndexMP4STSS || points[0].Offset != tc.at {
			t.Fatalf("%s: index %v from %q: %v", tc.name, points, source, err)
		}
		if found := mp4VideoSetup(tc.moov, facts) != ""; found != tc.found {
			t.Errorf("%s: found %v", tc.name, found)
		}
	}
}

// One request at most for the setup, and none while a play needs the service.
// Being refused isn't a try.
func TestPreviewSetupAsksOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		cost core.PreviewCost
		err  error
	}{
		{"it fails", core.PreviewCost{Requests: 1, Asked: 100}, core.ErrSourceUnavailable},
		{"it brings too little", core.PreviewCost{Requests: 1, Asked: 100}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, src := previewTestPlay(time.Unix(10000, 0))
			m.log = slog.New(slog.DiscardHandler)
			s.cur.info.KeyframesSource = core.KeyframeIndexMP4STSS
			s.cur.info.Keyframes[0].SampleSize = 100
			s.cur.info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", Width: 320, Height: 180, PixelFormat: "yuv420p"}}
			s.viewing.watched = 2 * time.Minute // enough for a title's first picture
			fills := 0
			s.cur.src = workerSource{previewTestSource: src, fill: func(context.Context) (core.PreviewCost, error) {
				fills++
				return tc.cost, tc.err
			}}
			find := func(fetch bool) (int, error) { return m.FindPreviewSetup(t.Context(), previewTestInput, fetch) }
			if sent, err := find(false); sent != 0 || err == nil || fills != 0 {
				t.Fatalf("a look sent %d requests: %v", sent, err)
			}
			m.pendingN = 1
			if sent, err := find(true); sent != 0 || err == nil || fills != 0 {
				t.Fatalf("%d requests while a play starts: %v", sent, err)
			}
			m.pendingN = 0
			if sent, err := find(true); sent != 1 || err == nil || s.previewCost.Requests != 1 {
				t.Fatalf("%d requests, %d counted: %v", sent, s.previewCost.Requests, err)
			}
			if sent, err := find(true); sent != 0 || !errors.Is(err, errors.ErrUnsupported) || fills != 1 {
				t.Errorf("asked %d times: %v", fills, err)
			}
		})
	}
}

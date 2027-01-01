package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// mountedSource is a film on a mounted cloud service. Only the play may read.
type mountedSource struct {
	core.MediaSource
	*bytes.Reader
	t     *testing.T
	attrs *os.File // can't be read, only asked for the file's attributes
	reads atomic.Int64
}

func (s *mountedSource) LocalFile() *os.File { return s.attrs }
func (s *mountedSource) LocalPreviewFile() (*os.File, error) {
	s.t.Error("opened a second handle on the mount")
	return nil, os.ErrInvalid
}
func (s *mountedSource) Size() int64       { return s.Reader.Size() }
func (s *mountedSource) Name() string      { return "film" }
func (s *mountedSource) ReleaseID() string { return "A" }
func (s *mountedSource) Close() error      { return s.attrs.Close() }
func (s *mountedSource) ReadAt(p []byte, off int64) (int, error) {
	return s.ReadAtContext(context.Background(), p, off)
}

func (s *mountedSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if ctx.Value(playBytesKey{}) == nil {
		s.t.Errorf("read %d bytes at %d, and not for the play", len(p), off)
		return 0, os.ErrInvalid
	}
	s.reads.Add(1)
	return s.Reader.ReadAt(p, off)
}

func mountedPlay(t *testing.T, content []byte) (*Manager, *generation, *mountedSource) {
	t.Helper()
	m, s, plain := ownTestPlay(t, content)
	attrs, err := os.OpenFile(plain.file.Name(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = attrs.Close() })
	src := &mountedSource{Reader: bytes.NewReader(content), t: t, attrs: attrs}
	s.cur.src = src
	s.cur.own.backing.Store(nil)
	m.bufs.New = func() any { b := make([]byte, 64<<10); return &b }
	m.opts.ReadAhead, m.opts.ChunkSize = 1, 64<<10
	t.Cleanup(s.cur.own.passing.end)
	m.ownBacking = func(*os.File) datafs.Backing { return datafs.Service }
	m.OwnPreviewsWhile(func(*core.StreamInfo) bool { return true })
	s.cur.info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", Width: 320, Height: 180, PixelFormat: "yuv420p", StreamIdentifier: "1", PreviewDecoderConfig: "known"}}
	s.cur.observation.Revision = core.SourceRevision(&core.PlaySession{Key: s.ident.key, Source: src})
	return m, s.cur, src
}

// minutePlay has a keyframe of size bytes at each of the minutes, a MiB apart
// or more. Its index tells how long they are.
func minutePlay(t *testing.T, minutes int, size int) (*Manager, *generation, *mountedSource) {
	t.Helper()
	step := max(1<<20, 2*size)
	m, g, src := mountedPlay(t, bytes.Repeat([]byte("0123456789abcdef"), (minutes+1)*step/16))
	var points []IndexPoint
	for i := range minutes {
		points = append(points, IndexPoint{Time: time.Duration(i) * time.Minute, Offset: int64(i*step + 100), SampleSize: uint32(size)})
	}
	g.info.Duration = time.Duration(minutes) * time.Minute
	g.setIndex(points, core.KeyframeIndexMP4STSS)
	return m, g, src
}

// caughtUp waits until the collector has seen all that went out.
func caughtUp(g *generation) {
	for {
		f := g.own.passing.feed.Load()
		if f == nil || len(f.full) == 0 && len(f.free) == cap(f.free) {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

// playRange delivers as slowly as the collector works.
func playRange(t *testing.T, m *Manager, g *generation, off, length int64) {
	t.Helper()
	for end := off + length; off < end; off += passingFeedBytes / 2 {
		part := min(passingFeedBytes/2, end-off)
		n, rerr, werr := m.copyFrom(withPlayBytes(t.Context(), g.sess), io.Discard, g, off, part, nil, false)
		if n != part || rerr != nil || werr != nil {
			t.Fatalf("the play got %d of %d bytes: %v, %v", n, part, rerr, werr)
		}
		caughtUp(g)
	}
}

// keptBytes is what the play has beside its buffers.
func keptBytes(m *Manager, g *generation) int64 {
	if g.own.passing.feed.Load() == nil {
		return m.ownPassing.Load()
	}
	return m.ownPassing.Load() - passingFeedBytes
}

// The worker makes a picture for each minute that has passed, however the film
// is delivered, and the mount sees no read but the play's.
func TestPassingPreviewWorker(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	const minutes = 4
	convert := func(args ...string) func(*testing.T, *Manager, *generation) {
		return func(t *testing.T, m *Manager, g *generation) {
			all := slices.Concat([]string{"-nostdin", "-v", "error", "-i", m.urlFor(g)}, args, []string{"-f", "null", "-"})
			if out, err := exec.CommandContext(t.Context(), ffmpeg, all...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		}
	}
	for _, film := range []struct {
		name  string
		index core.KeyframeIndexSource
		// The facts come from a library scan, and lack the decoder's setup.
		stored bool
	}{{"film.mkv", core.KeyframeIndexMKVCues, true}, {"film.mp4", core.KeyframeIndexMP4STSS, false}, {"film.mp4", core.KeyframeIndexMP4STSS, true}} {
		var content []byte
		for _, way := range []struct {
			name string
			play func(*testing.T, *Manager, *generation)
		}{
			{"direct", func(t *testing.T, m *Manager, g *generation) { playRange(t, m, g, 0, g.src.Size()) }},
			{"remux", convert("-c", "copy")},
			{"transcode", convert("-c:v", "mpeg4")},
		} {
			t.Run(fmt.Sprintf("%s %s stored %v", film.name, way.name, film.stored), func(t *testing.T) {
				t.Setenv("GORACE", "atexit_sleep_ms=0")
				if content == nil {
					content = previewFixture(t, ffmpeg, film.name, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=240", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5", "-sc_threshold", "0")
				}
				size := int64(len(content))
				info, err := transcode.ProbeSource(t.Context(), bytes.NewReader(content), size)
				if err != nil {
					t.Fatal(err)
				}
				if film.stored {
					info = scannedFacts(t, film.name, content)
				}
				points, index := containerIndexWithSource(t.Context(), bytes.NewReader(content), size)
				if index != film.index {
					t.Fatalf("index %s", index)
				}
				info.Keyframes, info.KeyframesSource = keyframesOf(points), index
				m, g, _ := mountedPlay(t, content)
				m.ctx = t.Context()
				g.info, g.ctx, g.token = *info, t.Context(), "testtoken"
				g.tmap = TimeMap{Size: size, Duration: info.Duration, Points: points}
				m.tokens = map[string]*generation{"play/" + g.token: g}
				mux := http.NewServeMux()
				mux.HandleFunc("/src/{session}/{token}", m.serveLoopback)
				loop := httptest.NewServer(mux)
				defer loop.Close()
				m.baseURL = loop.URL
				input := m.urlFor(g)

				way.play(t, m, g)
				caughtUp(g)
				if kept, whole := m.ownPassing.Load()-passingFeedBytes, g.own.passing.wholeSpans(); whole != minutes || kept == 0 || kept > size/4 {
					t.Fatalf("%d spans with %d of %d bytes kept, want %d spans of single pictures", whole, kept, size, minutes)
				}
				for tries := 0; tries < 2000 && film.index == core.KeyframeIndexMP4STSS && g.infoSnapshot().Video().PreviewDecoderConfig == ""; tries++ {
					time.Sleep(time.Millisecond)
				}
				*info = g.infoSnapshot() // as the next report brings it
				if film.index == core.KeyframeIndexMP4STSS && info.Video().PreviewDecoderConfig == "" {
					t.Fatal("the decoder's setup passed and wasn't taken")
				}
				var key string
				for key == "" {
					if key, _, _ = m.OwnPreviews(input); key == "" {
						time.Sleep(time.Millisecond)
					}
				}
				idle := make(chan struct{}, 1)
				thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, CacheDir: t.TempDir(), OnDemand: true, Logger: m.log, StoredPreview: func(string) string { return "" }, Ahead: transcode.PreviewAhead{
					Spacing: 10 * time.Second, Held: m.HeldPreviews, HeldParts: m.HeldParts, HeldInput: m.HeldPreviewInput, Own: m.OwnPreviews, Missing: m.PreviewsMissing, Playing: m.PreviewPlaying,
					Stored: func(ctx context.Context, input string) (string, error) {
						return "", m.ReadOwnPreviewFile(ctx, input, func(io.ReaderAt, int64) error { t.Error("Plex's hash was read ahead"); return nil })
					},
					MayWork: func(*core.StreamInfo) bool { return true },
					Idle: func() {
						select {
						case idle <- struct{}{}:
						default:
						}
					}}})
				defer thumbs.Close()
				thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: key, InputURL: input, Info: *info, AvailableUntil: time.Minute, LocalLifetime: g.ctx})
				for {
					sheet, _ := thumbs.TrickplaySheetSnapshot(key, info.Duration, 0, 6*minutes)
					made := 0
					for i, cell := range sheet.Cells {
						if len(cell) != 0 {
							made++
							if i%6 != 0 {
								t.Errorf("a picture for mark %d", i)
							}
						}
					}
					if made == minutes {
						break
					}
					<-idle
				}
				// Only the buffers and the parsed header stay.
				for tries := 0; ; tries++ {
					left := m.ownPassing.Load() - passingFeedBytes
					if head := g.preview.head.Load(); head != nil {
						left -= int64(cap(head.raw))
					}
					if left == 0 {
						break
					}
					if tries == 5000 {
						t.Fatalf("%d bytes stay", left)
					}
					time.Sleep(time.Millisecond)
				}
			})
		}
	}
}

// Jumps, restarts and overlapping connections keep every picture once.
func TestPassingBytesAreKeptOnce(t *testing.T) {
	const size, step = 200 << 10, 1 << 20
	for _, tc := range []struct {
		name  string
		play  func(read func(off, length int64))
		whole int
	}{
		{"in a row", func(read func(off, length int64)) { read(0, 3*step) }, 3},
		{"piece by piece", func(read func(off, length int64)) {
			for at := int64(0); at < 3*step; at += 1000 {
				read(at, 1000)
			}
		}, 3},
		{"restarted twice", func(read func(off, length int64)) { read(0, 3*step); read(0, 3*step); read(0, 3*step) }, 3},
		{"restarted in the middle of a picture", func(read func(off, length int64)) { read(0, 50<<10); read(0, step); read(0, step) }, 1},
		{"jump", func(read func(off, length int64)) { read(0, step); read(4*step, 2*step) }, 3},
		{"jump into a picture", func(read func(off, length int64)) { read(step+5000, 2*step) }, 1},
		{"two connections", func(read func(off, length int64)) { read(0, 100<<10); read(60<<10, 200<<10) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, g, src := minutePlay(t, 8, size)
				tc.play(func(off, length int64) { playRange(t, m, g, off, length) })
				p := &g.own.passing
				var kept int64
				for at, data := range p.ready.Load().spans {
					kept += int64(cap(data))
					want := make([]byte, size)
					if _, err := src.Reader.ReadAt(want, at); err != nil || !bytes.Equal(data, want) {
						t.Errorf("wrong bytes for the picture at %d", at)
					}
				}
				if p.wholeSpans() != tc.whole || kept != int64(tc.whole*size) {
					t.Errorf("%d pictures and %d bytes, want %d", p.wholeSpans(), kept, tc.whole)
				}
				// What the jumps left half goes soon, the rest when nobody comes for it.
				time.Sleep(passingRunAge + 2*passingLook)
				if got := keptBytes(m, g); got != kept {
					t.Errorf("%d bytes after a minute, want %d", got, kept)
				}
				time.Sleep(passingSpanAge)
				if got := keptBytes(m, g); got != 0 || len(p.ready.Load().spans) != 0 {
					t.Errorf("%d bytes stay", got)
				}
			})
		})
	}
}

// Without room the play goes on and only the pictures are missing. All plays
// share one limit, and a play that ends gives its part back.
func TestPassingBytesHaveALimit(t *testing.T) {
	for _, tc := range []struct{ memory, server int64 }{{math.MaxInt64, passingServerLimit}, {512 << 20, 32 << 20}} {
		t.Run(fmt.Sprint(tc.server>>20, " MiB"), func(t *testing.T) {
			defer debug.SetMemoryLimit(debug.SetMemoryLimit(tc.memory))
			synctest.Test(t, func(t *testing.T) {
				const size = 3 << 20
				m, one, _ := minutePlay(t, 12, size)
				plays := []*generation{one}
				for range 2 {
					_, g, _ := minutePlay(t, 12, size)
					plays = append(plays, g)
				}
				before := int64(0)
				for i, g := range plays {
					playRange(t, m, g, 0, g.src.Size())
					all := m.ownPassing.Load()
					if got := all - before; got > tc.server/2 || i == 0 && got < tc.server/2-2*size || all > tc.server {
						t.Errorf("play %d has %d bytes of %d", i, got, all)
					}
					before = all
				}
				for _, g := range plays {
					g.retire()
				}
				synctest.Wait()
				if got := m.ownPassing.Load(); got != 0 {
					t.Errorf("%d bytes stay after the last play", got)
				}
			})
		})
	}
}

// The play doesn't wait for the answer what its file is on.
func TestPassingBytesBeforeTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer datafs.Backing
		on     bool
		kept   bool
	}{{"service", datafs.Service, true, true}, {"disk", datafs.Disk, true, false}, {"off", datafs.Service, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, g, _ := minutePlay(t, 3, 100<<10)
				asked, answer := false, make(chan struct{})
				m.ownBacking = func(*os.File) datafs.Backing { asked = true; <-answer; return tc.answer }
				m.OwnPreviewsWhile(func(*core.StreamInfo) bool { return tc.on })
				playRange(t, m, g, 0, 1<<20)
				synctest.Wait()
				if asked != tc.on || (m.ownPassing.Load() != 0) != tc.on {
					t.Errorf("before the answer: asked %v, %d bytes", asked, m.ownPassing.Load())
				}
				close(answer)
				synctest.Wait()
				playRange(t, m, g, 1<<20, 1<<20)
				synctest.Wait()
				if (m.ownPassing.Load() != 0) != tc.kept {
					t.Errorf("%d bytes after the answer", m.ownPassing.Load())
				}
			})
		})
	}
}

// The index can come after the first bytes, and pictures that are there need
// no bytes.
func TestPassingBytesFollowWhatIsMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, g, _ := minutePlay(t, 4, 100<<10)
		points := g.tmap.Points
		g.setIndex(nil, "")
		playRange(t, m, g, 0, 200) // the first picture begins in here
		g.setIndex(points, core.KeyframeIndexMP4STSS)
		playRange(t, m, g, 200, 2<<20)
		if got := g.own.passing.wholeSpans(); got != 2 {
			t.Fatalf("%d pictures after a late index", got)
		}
		m.PreviewsMissing(previewTestInput, []time.Duration{time.Minute, 3 * time.Minute})
		synctest.Wait()
		playRange(t, m, g, 2<<20+200, 2<<20-200)
		var minutes []int64
		for at := range g.own.passing.ready.Load().spans {
			minutes = append(minutes, at>>20)
		}
		slices.Sort(minutes)
		if !slices.Equal(minutes, []int64{1, 3}) {
			t.Errorf("bytes for the minutes %v, want 1 and 3", minutes)
		}
		m.PreviewsMissing(previewTestInput, nil)
		synctest.Wait()
		if got := keptBytes(m, g); got != 0 {
			t.Errorf("%d bytes stay for pictures that are there", got)
		}
	})
}

// Only the file's attributes are asked for before a picture. A replaced file
// ends pictures for the play.
func TestPassingPreviewsWatchTheFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, g, src := minutePlay(t, 3, 100<<10)
		playRange(t, m, g, 0, 2<<20)
		openedOwn(t, m)
		has, busy := m.HeldPreviews(previewTestInput)
		if has == nil || busy || !has(0) || !has(time.Minute) || has(2*time.Minute) {
			t.Fatal("not what has passed is offered")
		}
		if data, err := m.readHeldSpan(t.Context(), g, 100, 100<<10); err != nil || len(data) != 100<<10 {
			t.Fatalf("%d bytes, %v", len(data), err)
		}
		if _, err := m.readHeldSpan(t.Context(), g, 2<<20+100, 100<<10); !errors.Is(err, core.ErrPreviewBusy) {
			t.Errorf("a picture that hasn't passed: %v", err)
		}
		time.Sleep(time.Second)
		if err := os.Chtimes(filepath.Clean(src.attrs.Name()), time.Time{}, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		if _, err := m.readHeldSpan(t.Context(), g, 100, 100<<10); !errors.Is(err, errOwnFileChanged) {
			t.Errorf("after a change: %v", err)
		}
		if key, _, _ := m.OwnPreviews(previewTestInput); key != "" {
			t.Error("a changed file still counts")
		}
	})
}

// Bytes copied before the first look at the file are of the file that the play
// opened. It can have changed until then.
func TestPassingBytesBelongToTheOpenedFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, g, src := minutePlay(t, 3, 100<<10)
		playRange(t, m, g, 0, 2<<20)
		if err := os.Chtimes(src.attrs.Name(), time.Time{}, time.Unix(1000, 0)); err != nil {
			t.Fatal(err)
		}
		m.OwnPreviews(previewTestInput)
		synctest.Wait()
		if key, _, _ := m.OwnPreviews(previewTestInput); key != "" || m.ownPassing.Load() != 0 {
			t.Errorf("key %q and %d bytes of an earlier file", key, m.ownPassing.Load())
		}
	})
}

// A mount can hang when it's asked. Then no other play asks too, and a play
// that ends gives everything back.
func TestPassingBytesOfAMountThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, g, src := minutePlay(t, 3, 100<<10)
		var asked atomic.Int32
		answer := make(chan struct{})
		m.ownBacking = func(*os.File) datafs.Backing { asked.Add(1); <-answer; return datafs.Service }
		playRange(t, m, g, 0, 1<<20)
		synctest.Wait()
		_, other, _ := minutePlay(t, 3, 100<<10)
		playRange(t, m, other, 0, 1<<20)
		m.OwnPreviews(previewTestInput)
		synctest.Wait()
		if asked.Load() != 1 {
			t.Errorf("%d questions are open", asked.Load())
		}
		feed := g.own.passing.feed.Load()
		other.retire()
		g.retire()
		synctest.Wait()
		if _, err := src.attrs.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("the question keeps the source open: %v", err)
		}
		if got := m.ownPassing.Load(); got != 0 {
			t.Errorf("%d bytes stay", got)
		}
		feed.give(0, make([]byte, 2*passingFeedBytes)) // a response that is still under way
		m.feedPassing(withPlayBytes(t.Context(), g.sess), g)
		close(answer)
		synctest.Wait()
		if got := m.ownPassing.Load(); got != 0 || g.own.passing.feed.Load() != nil {
			t.Errorf("%d bytes came back", got)
		}
	})
}

// When nothing more can come of a play, all is given back at once, with the
// parsed header. That goes for a panic too.
func TestPassingBytesEndWithPreviews(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, m *Manager, g *generation){
		"a slow file": func(t *testing.T, m *Manager, g *generation) {
			openedOwn(t, m)
			_ = m.ownWork(t.Context(), g, func(*os.File) error { time.Sleep(ownReadLimit); return nil })
		},
		"a layout nobody knows": func(t *testing.T, m *Manager, g *generation) {
			for range previewSpanTries {
				g.preview.noteOdd()
			}
			time.Sleep(passingLook)
		},
		"switched off while paused": func(t *testing.T, m *Manager, g *generation) {
			m.OwnPreviewsWhile(func(*core.StreamInfo) bool { return false })
			time.Sleep(passingLook)
		},
		"a panic": func(t *testing.T, m *Manager, g *generation) {
			m.OwnPreviewsWhile(func(*core.StreamInfo) bool { panic("test") })
			time.Sleep(passingLook)
		},
		"the end": func(t *testing.T, m *Manager, g *generation) { g.retire() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, g, _ := minutePlay(t, 3, 100<<10)
				playRange(t, m, g, 0, 1<<20)
				if keptBytes(m, g) == 0 {
					t.Fatal("nothing was kept")
				}
				end(t, m, g)
				synctest.Wait()
				if got := m.ownPassing.Load(); got != 0 || g.own.passing.feed.Load() != nil || g.own.passing.ready.Load() != nil {
					t.Errorf("%d bytes stay", got)
				}
			})
		})
	}
}

// A film that can have no pictures keeps nothing, and the index can still come
// or not.
func TestPassingBytesOfAFilmWithoutPictures(t *testing.T) {
	turned := 90.0
	for name, change := range map[string]func(*generation){
		"turned":           func(g *generation) { g.info.Streams[0].Rotation = &turned },
		"wide pixels":      func(g *generation) { g.info.Streams[0].SampleAspectRatio = "4:3" },
		"another format":   func(g *generation) { g.info.Streams[0].PixelFormat = "yuv422p" },
		"two videos":       func(g *generation) { g.info.Streams = append(g.info.Streams, g.info.Streams[0]) },
		"too long":         func(g *generation) { g.info.Duration = 25 * time.Hour },
		"no video":         func(g *generation) { g.info.Streams[0].Type = "audio" },
		"an unknown index": func(g *generation) { g.info.KeyframesSource = "" },
		"no index at the end": func(g *generation) {
			g.setIndex(nil, "")
			g.indexReady = make(chan struct{})
			time.AfterFunc(time.Minute, g.markIndexReady)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, g, _ := minutePlay(t, 3, 100<<10)
				change(g)
				playRange(t, m, g, 0, 1<<20)
				if waits := g.indexReady != nil; (g.own.passing.feed.Load() != nil) != waits {
					t.Errorf("there is a collector: %v", !waits)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if got := m.ownPassing.Load(); got != 0 || !g.own.passing.over.Load() {
					t.Errorf("%d bytes stay", got)
				}
			})
		})
	}
}

// Facts and index are of one moment: while they change together, no play is
// given up because of a mixture.
func TestPassingBytesSeeFactsAndIndexTogether(t *testing.T) {
	m, g, _ := minutePlay(t, 3, 100<<10)
	service := datafs.Service
	g.own.backing.Store(&service)
	points := g.tmap.Points
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				g.setIndex(nil, "")
				g.setIndex(points, core.KeyframeIndexMP4STSS)
			}
		}
	}()
	c := &passingCollector{m: m, g: g, file: g.src.Size(), feed: &passingFeed{}}
	for range 20000 {
		if !c.look() {
			t.Error("gave up")
			break
		}
	}
	close(stop)
	<-done
}

// flushed notes what happens between a response's first Write and its Flush.
type flushed struct {
	http.ResponseWriter
	wrote, flush func()
	first        bool
}

func (w *flushed) Write(p []byte) (int, error) {
	if !w.first {
		w.first = true
		w.wrote()
	}
	return len(p), nil
}
func (w *flushed) Flush() { w.flush() }

// The delivery only copies, whatever has to be done with the bytes and whoever
// has the locks. Here a header of many MB is waiting to be parsed.
func TestPassingBytesDontHoldUpTheDelivery(t *testing.T) {
	header := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	content := append(slices.Concat(header, []byte{0xec, 0x10, 0x60, 0, 0}), make([]byte, 8<<20)...) // 6 MiB in front of the tracks
	m, g, _ := mountedPlay(t, content)
	g.info.Duration = time.Minute
	g.setIndex([]IndexPoint{{Time: 0, Offset: 7 << 20}}, core.KeyframeIndexMKVCues)
	entered, letGo := make(chan struct{}), make(chan struct{})
	calls := 0
	m.OwnPreviewsWhile(func(*core.StreamInfo) bool {
		if calls++; calls == 2 { // the collector stands still before its first look
			close(entered)
			<-letGo
		}
		return true
	})
	ctx := withPlayBytes(t.Context(), g.sess)
	m.feedPassing(ctx, g)
	<-entered
	feed := g.own.passing.feed.Load()
	unlock := func() {}
	var before, after runtime.MemStats
	w := &flushed{ResponseWriter: httptest.NewRecorder(), wrote: func() {
		g.mu.Lock()
		g.preview.headMu.Lock()
		g.preview.mu.Lock()
		g.indexedMu.Lock()
		unlock = func() { g.indexedMu.Unlock(); g.preview.mu.Unlock(); g.preview.headMu.Unlock(); g.mu.Unlock() }
		runtime.ReadMemStats(&before)
	}, flush: func() {
		runtime.ReadMemStats(&after)
		if len(feed.full) == 0 {
			t.Error("nothing was handed over before the flush")
		}
		unlock()
	}}
	n, rerr, werr := m.copyFrom(ctx, w, g, 0, 6<<20, nil, false)
	if n != 6<<20 || rerr != nil || werr != nil {
		t.Fatalf("%d bytes: %v, %v", n, rerr, werr)
	}
	// The reader beside the delivery takes its own buffers.
	if got := after.TotalAlloc - before.TotalAlloc; got > 256<<10 {
		t.Errorf("%d bytes allocated between the first write and its flush", got)
	}
	if got := len(feed.full); got != cap(feed.full) {
		t.Errorf("%d of %d buffers are waiting", got, cap(feed.full))
	}
	close(letGo)
	caughtUp(g)
}

func TestPassingFeedCopiesOnly(t *testing.T) {
	f := &passingFeed{free: make(chan []byte, 2), full: make(chan passingPiece, 2)}
	b := bytes.Repeat([]byte("0123"), 1000)
	buffers := [][]byte{make([]byte, 1000), make([]byte, 1000)}
	allocs := testing.AllocsPerRun(100, func() {
		f.free <- buffers[0]
		f.free <- buffers[1]
		f.give(7, b) // more than there is room for
		for at := int64(7); len(f.full) != 0; at += 1000 {
			if piece := <-f.full; piece.off != at || !bytes.Equal(piece.data, b[at-7:][:1000]) {
				t.Errorf("wrong bytes at %d", piece.off)
			}
		}
	})
	if allocs != 0 {
		t.Errorf("%v allocations", allocs)
	}
}

// The header that stays with the play counts, and goes with the collector.
func TestPassingHeaderIsCharged(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	content := previewFixture(t, ffmpeg, "film.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=60", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5")
	points, index := containerIndexWithSource(t.Context(), bytes.NewReader(content), int64(len(content)))
	synctest.Test(t, func(t *testing.T) {
		m, g, _ := mountedPlay(t, content)
		g.info.Duration = time.Minute
		g.setIndex(points, index)
		for at := int64(0); at < points[0].Offset; at += 100 { // a player that reads little at a time
			playRange(t, m, g, at, min(100, points[0].Offset-at))
		}
		head := g.preview.head.Load()
		if head == nil {
			t.Fatal("no header")
		}
		if got := keptBytes(m, g); got != int64(cap(head.raw)) {
			t.Errorf("%d bytes are charged for a header of %d", got, cap(head.raw))
		}
		g.own.passing.end()
		synctest.Wait()
		if got := m.ownPassing.Load(); got != 0 || g.preview.head.Load() != nil {
			t.Errorf("%d bytes after the end", got)
		}
	})
}

// A player reads a little more than the first try to parse the header had, and
// jumps away.
func TestPassingHeaderBeforeAJump(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	content := previewFixture(t, ffmpeg, "film.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=60", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5")
	points, index := containerIndexWithSource(t.Context(), bytes.NewReader(content), int64(len(content)))
	first := points[0].Offset
	whole := int64(sort.Search(int(first), func(n int) bool {
		head, _ := parseMatroskaPreviewHead(content[:n], first)
		return head != nil
	}))
	if whole+10 >= first {
		t.Skip("nothing stands between the setup and the first keyframe")
	}
	synctest.Test(t, func(t *testing.T) {
		m, g, _ := mountedPlay(t, content)
		g.info.Duration = time.Minute
		g.setIndex(points, index)
		playRange(t, m, g, 0, whole-1)
		playRange(t, m, g, whole-1, 5)
		playRange(t, m, g, points[1].Offset, 100)
		if g.preview.head.Load() == nil {
			t.Error("the header went out and wasn't parsed")
		}
	})
}

// A header with a lot in front of its tracks costs no more than the limit, and
// that only until it's clear.
func TestPassingHeaderHasALimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		header := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
		void := []byte{0xec, 0x11, 0x40, 0, 0} // 20 MiB
		content := append(slices.Concat(header, void), make([]byte, 21<<20)...)
		m, g, _ := mountedPlay(t, content)
		g.info.Duration = time.Minute
		g.setIndex([]IndexPoint{{Time: 0, Offset: 20<<20 + 100}}, core.KeyframeIndexMKVCues)
		for off := int64(0); off < 9<<20; off += 1 << 20 {
			playRange(t, m, g, off, 1<<20)
			if got := keptBytes(m, g); got > indexedHeaderLimit {
				t.Errorf("%d bytes of the header", got)
			}
		}
		synctest.Wait()
		if got := m.ownPassing.Load(); got != 0 || !g.own.passing.over.Load() {
			t.Errorf("%d bytes stay of a header without tracks", got)
		}
	})
}

// Two bytes of a stranger's header must not become many more here.
func TestPreviewHeadOfManyElements(t *testing.T) {
	element := func(id []byte, content []byte) []byte {
		return append(binary.BigEndian.AppendUint32(slices.Clone(id), 0x10000000|uint32(len(content))), content...)
	}
	number, kind := []byte{0xd7, 0x81, 1}, []byte{0x83, 0x81, 1}
	film := func(inTracks, inTrack int) []byte {
		void := []byte{0xec, 0x80}
		track := element([]byte{0xae}, slices.Concat(number, kind, bytes.Repeat(void, inTrack)))
		return slices.Concat([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x80, 0x18, 0x53, 0x80, 0x67, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
			element([]byte{0x15, 0x49, 0xa9, 0x66}, nil), element([]byte{0x16, 0x54, 0xae, 0x6b}, slices.Concat(track, bytes.Repeat(void, inTracks))))
	}
	for _, tc := range []struct {
		name              string
		inTracks, inTrack int
		ok                bool
	}{{"few", 300, 300, true}, {"many", 900000, 0, false}, {"many in a track", 0, 900000, false}} {
		data := film(tc.inTracks, tc.inTrack)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		head, err := parseMatroskaPreviewHead(data, 8<<20)
		runtime.ReadMemStats(&after)
		if (head != nil) != tc.ok || (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
		if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
			t.Errorf("%s: %d bytes allocated for a header of %d", tc.name, got, len(data))
		}
	}
}

// A film that is too long for the worker gets no marks, however long it claims
// to be.
func TestPassingMarksOfALongFilm(t *testing.T) {
	index := previewIndex{size: 1000, points: []IndexPoint{{Offset: 100, SampleSize: 100}}, source: core.KeyframeIndexMP4STSS}
	for length, want := range map[time.Duration]int{90 * time.Second: 2, 24 * time.Hour: 1440, 25 * time.Hour: 0, math.MaxInt64: 0} {
		index.length = length
		minutes := 0
		for _, mark := range passingMarks(index) {
			minutes += len(mark.minutes)
		}
		if minutes != want {
			t.Errorf("%d minutes of %v, want %d", minutes, length, want)
		}
	}
}

// The setup of an MP4 is found in passing bytes however they are cut, and a
// broken file ends the search.
func TestPassingMP4Setup(t *testing.T) {
	ftyp, moov := setupBox("ftyp", make([]byte, 16)), setupBox("moov", setupTrack("vide", setupStsd()))
	mdat := setupBox("mdat", make([]byte, 100<<10))
	for _, tc := range []struct {
		name  string
		film  []byte
		found bool
	}{
		{"at the start", slices.Concat(ftyp, moov, mdat), true},
		{"at the end", slices.Concat(ftyp, mdat, moov), true},
		{"across a piece", slices.Concat(ftyp, setupBox("free", make([]byte, 65400)), moov, mdat), true},
		{"the start of a long one", slices.Concat(ftyp, setupBox("moov", setupTrack("vide", setupStsd()), make([]byte, 200<<10)), mdat), true},
		{"with a cover behind it", slices.Concat(ftyp, setupBox("moov", setupTrack("vide", setupStsd()), setupBox("free", make([]byte, 5000)), setupTrack("vide", setupStsd(), 2)), mdat), false},
		{"beyond the end", slices.Concat(ftyp, longBox("moov", 1<<40), mdat), false},
		{"none", slices.Concat(ftyp, mdat), false},
		{"noise", bytes.Repeat([]byte{0, 0, 0, 9}, 50<<10), false},
	} {
		for _, step := range []int64{1000, 64 << 10} {
			t.Run(fmt.Sprint(tc.name, " by ", step), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					m, g, _ := mountedPlay(t, tc.film)
					g.info.Streams[0].PreviewDecoderConfig = ""
					g.info.Duration = time.Minute
					g.setIndex([]IndexPoint{{Time: 0, Offset: 60, SampleSize: 50}}, core.KeyframeIndexMP4STSS)
					for off := int64(0); off < g.src.Size(); off += step {
						playRange(t, m, g, off, min(step, g.src.Size()-off))
					}
					synctest.Wait()
					if got := g.infoSnapshot().Video().PreviewDecoderConfig != ""; got != tc.found {
						t.Errorf("found %v", got)
					}
					if !tc.found && (m.ownPassing.Load() != 0 || !g.own.passing.over.Load()) {
						t.Errorf("%d bytes stay for a film without pictures", m.ownPassing.Load())
					}
					if got := keptBytes(m, g); tc.found && got != 50 {
						t.Errorf("%d bytes are kept, want one picture", got)
					}
					g.retire()
					synctest.Wait()
					if got := m.ownPassing.Load(); got != 0 {
						t.Errorf("%d bytes unaccounted for", got)
					}
				})
			})
		}
	}
}

// The cost for the delivery, and for the collector beside it with one picture
// in every MiB, far more than in a film.
func BenchmarkPassingBytes(b *testing.B) {
	buf := make([]byte, 1<<20)
	b.Run("delivery", func(b *testing.B) {
		f := &passingFeed{free: make(chan []byte, 1), full: make(chan passingPiece, 1)}
		f.free <- make([]byte, len(buf))
		b.SetBytes(int64(len(buf)))
		for b.Loop() {
			f.give(0, buf)
			piece := <-f.full
			f.free <- piece.data
		}
	})
	b.Run("collector", func(b *testing.B) {
		m := &Manager{log: slog.New(slog.DiscardHandler)}
		g := &generation{sess: &session{}}
		b.SetBytes(int64(16 * len(buf)))
		for b.Loop() {
			c := &passingCollector{m: m, g: g, feed: &passingFeed{}, ready: true, source: core.KeyframeIndexMP4STSS}
			c.mp4.over = true
			for i := range 16 {
				c.marks = append(c.marks, passingMark{IndexPoint{Offset: int64(i<<20 + 100)}, 900 << 10, []time.Duration{0}})
			}
			for at := range 16 {
				c.take(int64(at<<20), buf)
			}
			c.dropAll(func(passingMark, *passingSpan) bool { return true })
		}
	})
}

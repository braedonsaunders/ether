package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// localPreviewSource is a local file. Previews may not read through it: that
// is the play's own handle.
type localPreviewSource struct {
	core.MediaSource
	file    *os.File
	size    int64
	t       *testing.T
	preview *os.File
	opening func() error // before the second handle is there
	keying  func()       // while the key is made
}

func (s *localPreviewSource) LocalPreviewFile() (file *os.File, err error) {
	if s.opening != nil {
		if err := s.opening(); err != nil {
			return nil, err
		}
	}
	if s.preview == nil {
		s.preview, err = os.Open(s.file.Name())
	}
	return s.preview, err
}
func (s *localPreviewSource) LocalFilePath() string {
	if s.keying != nil {
		s.keying()
	}
	return s.file.Name()
}

func (s *localPreviewSource) LocalFile() *os.File { return s.file }
func (s *localPreviewSource) Size() int64         { return s.size }
func (s *localPreviewSource) Name() string        { return "film" }
func (s *localPreviewSource) ReleaseID() string   { return "A" }
func (s *localPreviewSource) ReadAt([]byte, int64) (int, error) {
	s.t.Error("a preview read through the play's source")
	return 0, io.EOF
}

// ownTestPlay is a play of a local file that has been well for a while. The
// manager's clock stands still, so it stays well.
func ownTestPlay(t *testing.T, content []byte) (*Manager, *session, *localPreviewSource) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m, s, _ := previewTestPlay(time.Now())
	src := &localPreviewSource{file: file, size: int64(len(content)), t: t}
	t.Cleanup(func() {
		_ = file.Close()
		if src.preview != nil {
			_ = src.preview.Close()
		}
	})
	g := s.cur
	g.src, g.res, g.info.KeyframesSource = src, &core.Resolution{Release: core.Release{ID: "A"}}, core.KeyframeIndexMKVCues
	last := g.info.Keyframes[1]
	g.info.Keyframes = []core.KeyframePoint{{Time: 40 * time.Second, Offset: 1}, {Time: last.Time, Offset: src.size}}
	g.tmap.Points = []IndexPoint{{Time: 0, Offset: 1}}
	m.log = slog.New(slog.DiscardHandler)
	disk := datafs.Disk
	g.own.backing.Store(&disk)
	return m, s, src
}

// opened asks as reports of the play do, until the file is known.
func openedOwn(t *testing.T, m *Manager) string {
	t.Helper()
	if key, now, _ := m.OwnPreviews(previewTestInput); key != "" || now {
		t.Error("an answer before the file was opened")
	}
	synctest.Wait()
	key, now, _ := m.OwnPreviews(previewTestInput)
	if key == "" || !now {
		t.Fatalf("no previews: key %q, now %v", key, now)
	}
	return key
}

func TestOwnPreviewsUseAHandleOfTheirOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, src := ownTestPlay(t, []byte("0123456789"))
		g := s.cur
		s.viewerState = "buffering"
		m.OwnPreviews(previewTestInput)
		synctest.Wait()
		points := g.tmap.Points
		s.viewerState, g.tmap.Points = "playing", nil
		m.OwnPreviews(previewTestInput)
		synctest.Wait()
		if g.own.file != nil || m.HeldParts(previewTestInput) != 0 {
			t.Fatal("opened for a play in trouble or without an index")
		}
		g.tmap.Points = points
		key := openedOwn(t, m)
		if want := core.TrickplayCacheKey(&core.PlaySession{Resolution: g.res, Source: src}); key != want {
			t.Errorf("key %q, want %q", key, want)
		}
		if g.own.file != src.preview || m.HeldParts(previewTestInput) != 1 {
			t.Error("the play's own handle is used")
		}
		data, err := m.readHeldSpan(t.Context(), g, 2, 3)
		if err != nil || string(data) != "234" {
			t.Errorf("read %q, %v", data, err)
		}
		// The file is replaced while the handles stay open.
		other := src.file.Name() + ".new"
		if err := errors.Join(os.WriteFile(other, []byte("abcdefghij"), 0o600), os.Rename(other, src.file.Name())); err != nil {
			t.Skip(err) // an open file can't be replaced here
		}
		if _, err := m.readHeldSpan(t.Context(), g, 6, 1); !errors.Is(err, errOwnFileChanged) {
			t.Errorf("read a replaced file: %v", err)
		}
		if key, _, _ := m.OwnPreviews(previewTestInput); key != "" || m.HeldParts(previewTestInput) != 0 {
			t.Error("a replaced file still counts")
		}
	})
}

func TestOwnPreviewWorkEnds(t *testing.T) {
	disk := errors.New("disk")
	for _, tc := range []struct {
		name   string
		takes  time.Duration
		err    error
		cancel time.Duration
		wait   time.Duration // of the caller
		want   error
		over   bool
	}{
		{"quick", time.Second, nil, 0, time.Second, nil, false},
		{"a mounted service", 9 * time.Second, nil, 0, 9 * time.Second, nil, false},
		{"error", 0, disk, 0, 0, disk, true},
		{"slow", 15 * time.Second, nil, 0, ownReadLimit, core.ErrNotAvailable, true},
		{"given way", 2 * time.Second, nil, time.Second, time.Second, context.Canceled, false},
		{"given way, then an error", 2 * time.Second, disk, time.Second, time.Second, context.Canceled, true},
		{"given way, then slow", 15 * time.Second, nil, time.Second, time.Second, context.Canceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s, _ := ownTestPlay(t, make([]byte, 100))
				openedOwn(t, m)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel != 0 {
					time.AfterFunc(tc.cancel, cancel)
				}
				start := time.Now()
				err := m.ownWork(ctx, s.cur, func(*os.File) error { time.Sleep(tc.takes); return tc.err })
				if took := time.Since(start); took != tc.wait || !errors.Is(err, tc.want) {
					t.Errorf("waited %v for %v, want %v for %v", took, err, tc.wait, tc.want)
				}
				if tc.takes > tc.wait {
					// It keeps the only place, but no other kind of title waits for it.
					_, another, _ := ownTestPlay(t, make([]byte, 100))
					if err := m.ownWork(t.Context(), another.cur, func(*os.File) error { t.Error("a second read"); return nil }); !errors.Is(err, core.ErrPreviewBusy) && !errors.Is(err, core.ErrNotAvailable) {
						t.Errorf("beside the first: %v", err)
					}
					if m.previewAheadReading.Load() {
						t.Error("held pictures of other titles wait too")
					}
				}
				time.Sleep(20 * time.Second)
				synctest.Wait()
				if m.ownPreviewReading.Load() || s.cur.refs != 0 {
					t.Error("the place was not given back")
				}
				if key, _, _ := m.OwnPreviews(previewTestInput); (key == "") != tc.over {
					t.Errorf("over for this play: %v, want %v", key == "", tc.over)
				}
			})
		})
	}
}

// Files rest nine times as long as they worked, all together: two films can be
// on one disk. What looks like a download gets five seconds at least.
func TestOwnPreviewsRest(t *testing.T) {
	for _, tc := range []struct{ takes, rest time.Duration }{
		{time.Millisecond, 9 * time.Millisecond},
		{100 * time.Millisecond, 900 * time.Millisecond},
		{200 * time.Millisecond, 5 * time.Second},
		{2 * time.Second, 18 * time.Second},
	} {
		synctest.Test(t, func(t *testing.T) {
			m, s, _ := ownTestPlay(t, make([]byte, 100))
			_, other, _ := ownTestPlay(t, make([]byte, 100))
			other.id = "other"
			m.sessions[other.id], m.tokens["other/one"] = other, other.cur
			openedOwn(t, m)
			work := func(*os.File) error { time.Sleep(tc.takes); return nil }
			if err := m.ownWork(t.Context(), s.cur, work); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			for {
				err := m.ownWork(t.Context(), other.cur, nil)
				if err == nil {
					break
				}
				if _, busy := m.HeldPreviews(previewTestInput); !errors.Is(err, core.ErrPreviewBusy) || !busy {
					t.Fatalf("while resting: %v, busy %v", err, busy)
				}
				time.Sleep(time.Millisecond)
			}
			if rest := time.Since(start); rest != tc.rest {
				t.Errorf("work of %v, rest %v, want %v", tc.takes, rest, tc.rest)
			}
		})
	}
}

// A picture that needs more after a slow read goes on where it was.
func TestOwnPreviewReadGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, src := ownTestPlay(t, []byte("0123456789abcdefghij"))
		openedOwn(t, m)
		g := s.cur
		if data, err := m.readHeldSpan(t.Context(), g, 0, 10); err != nil || string(data) != "0123456789" {
			t.Fatalf("%q, %v", data, err)
		}
		until := time.Now().Add(18 * time.Second)
		m.ownPreviewRest.Store(&until)
		if _, err := m.readHeldSpan(t.Context(), g, 10, 5); !errors.Is(err, core.ErrPreviewBusy) {
			t.Fatalf("read during the rest: %v", err)
		}
		time.Sleep(18 * time.Second)
		// Whoever read the beginning again would see this.
		info, err := os.Stat(src.file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.WriteFile(src.file.Name(), []byte("XXXXXXXXXXabcdefghij"), 0o600), os.Chtimes(src.file.Name(), time.Time{}, info.ModTime())); err != nil {
			t.Fatal(err)
		}
		if data, err := m.readHeldSpan(t.Context(), g, 0, 15); err != nil || string(data) != "0123456789abcde" {
			t.Errorf("%q, %v", data, err)
		}
	})
}

// Two reads far apart rest in between, and the second try starts with the
// second.
func TestOwnPreviewFileIsReadInSteps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, _ := ownTestPlay(t, []byte("0123456789abcdefghij"))
		openedOwn(t, m)
		steps := 0
		read := func() (string, error) {
			first, last := make([]byte, 3), make([]byte, 3)
			err := m.ReadOwnPreviewFile(t.Context(), previewTestInput, func(film io.ReaderAt, size int64) error {
				if _, err := film.ReadAt(first, 0); err != nil {
					return err
				}
				if steps++; steps == 1 { // the first read was a slow one
					until := time.Now().Add(18 * time.Second)
					m.ownPreviewRest.Store(&until)
				}
				_, err := film.ReadAt(last, size-3)
				return err
			})
			return string(first) + string(last), err
		}
		if _, err := read(); !errors.Is(err, core.ErrPreviewBusy) || len(s.cur.own.runs) == 0 {
			t.Fatalf("no rest between the reads: %v", err)
		}
		if _, err := read(); !errors.Is(err, core.ErrPreviewBusy) || steps != 2 {
			t.Errorf("the first result was lost: %v", err)
		}
		time.Sleep(18 * time.Second)
		if got, err := read(); err != nil || got != "012hij" || s.cur.own.runs != nil {
			t.Errorf("read %q, %v, %d runs kept", got, err, len(s.cur.own.runs))
		}
	})
}

// Opening the file can take long. Nothing is read when it's too late for it.
func TestOwnPreviewStopsBetweenTheSteps(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes time.Duration
		after func(m *Manager, s *session, cancel func())
		over  bool
	}{
		{"the caller has gone", time.Second, func(_ *Manager, _ *session, cancel func()) { cancel() }, false},
		{"the caller goes during the last question", time.Second, func(m *Manager, _ *session, cancel func()) {
			now := m.now
			m.now = func() time.Time { cancel(); return now() }
		}, false},
		{"a play is in trouble", time.Second, func(m *Manager, s *session, _ func()) { s.previewStall = m.now() }, false},
		{"over the limit", ownReadLimit, func(*Manager, *session, func()) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s, src := ownTestPlay(t, make([]byte, 100))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				src.opening = func() error { time.Sleep(tc.takes); tc.after(m, s, cancel); return nil }
				err := m.ownWork(ctx, s.cur, func(*os.File) error { t.Error("read all the same"); return nil })
				if err == nil {
					t.Error("no error for work that wasn't done")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if over := s.ownPreviewsOver.Load(); over != tc.over {
					t.Errorf("over for this play: %v, want %v", over, tc.over)
				}
			})
		})
	}
}

// An edit during a read leaves no bytes behind.
func TestOwnPreviewReadChecksTheFileAfterwards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, src := ownTestPlay(t, make([]byte, 100))
		openedOwn(t, m)
		err := m.ownWork(t.Context(), s.cur, func(*os.File) error {
			return os.Chtimes(src.file.Name(), time.Time{}, time.Unix(1000, 0))
		})
		if !errors.Is(err, errOwnFileChanged) || !s.ownPreviewsOver.Load() {
			t.Errorf("read during an edit: %v", err)
		}
	})
}

// The viewer moves on during the rests. Only the picture in work keeps bytes.
func TestOwnPreviewKeepsRunsOfOnePicture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, _ := ownTestPlay(t, make([]byte, 100))
		openedOwn(t, m)
		g := s.cur
		for _, picture := range []int64{10, 40, 70} {
			g.ownReadFor(picture)
			if _, err := m.readHeldSpan(t.Context(), g, picture, 5); err != nil {
				t.Fatal(err)
			}
			g.ownReadDone(core.ErrPreviewBusy)
			if len(g.own.runs) != 1 || g.own.runs[0].at != picture {
				t.Errorf("%d runs kept for the picture at %d", len(g.own.runs), picture)
			}
		}
	})
}

// Whoever gets the place just after a long read still lets the file rest.
func TestOwnPreviewRestIsCheckedInThePlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, s, _ := ownTestPlay(t, make([]byte, 100))
		openedOwn(t, m)
		soon := time.Now().Add(100 * time.Millisecond)
		m.ownPreviewRest.Store(&soon)
		time.AfterFunc(50*time.Millisecond, func() { // another read ends while this one waits
			until := time.Now().Add(18 * time.Second)
			m.ownPreviewRest.Store(&until)
		})
		if err := m.ownWork(t.Context(), s.cur, func(*os.File) error { t.Error("read during the rest"); return nil }); !errors.Is(err, core.ErrPreviewBusy) {
			t.Errorf("got %v", err)
		}
		if m.ownPreviewReading.Load() {
			t.Error("the place was not given back")
		}
	})
}

// An edit while the file is opened leaves no key: pictures of one revision
// would go under the key of another.
func TestOwnPreviewKeyIsOfTheOpenedFile(t *testing.T) {
	for name, edit := range map[string]func(path string, src *localPreviewSource) error{
		"while the key is made": func(path string, src *localPreviewSource) error {
			var err error
			src.keying = func() { err = os.Chtimes(path, time.Time{}, time.Unix(1000, 0)) }
			return err
		},
		"longer than the play's source": func(path string, _ *localPreviewSource) error {
			return os.WriteFile(path, make([]byte, 200), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s, src := ownTestPlay(t, make([]byte, 100))
				if err := edit(src.file.Name(), src); err != nil {
					t.Fatal(err)
				}
				if err := m.ownWork(t.Context(), s.cur, nil); !errors.Is(err, errOwnFileChanged) || s.cur.own.key.Load() != nil {
					t.Errorf("opened with a key: %v", err)
				}
			})
		})
	}
}

// A jump, a start or a stall of any local file stops previews from all of them.
func TestOwnPreviewsWatchAllLocalPlays(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(m *Manager, own, other *session)
		now    bool
	}{
		{"all well", func(*Manager, *session, *session) {}, true},
		{"jump here", func(m *Manager, own, _ *session) { own.directRead.since = m.now() }, false},
		{"jump in the other", func(m *Manager, _, other *session) { other.directRead.since = m.now() }, false},
		{"stall in the other", func(m *Manager, _, other *session) { other.previewStall = m.now() }, false},
		{"the other began", func(m *Manager, _, other *session) { other.genSince = m.now() }, false},
		{"another start", func(m *Manager, _, _ *session) { m.pendingN++ }, false},
		{"paused here", func(_ *Manager, own, _ *session) { own.viewerState = "paused" }, false},
		{"stall of a film in several files", func(m *Manager, _, other *session) {
			other.cur.src, other.cur.res = &previewReadSource{Reader: bytes.NewReader(nil)}, &core.Resolution{Release: core.Release{ID: "local:1"}}
			other.previewStall = m.now()
		}, false},
		{"stall of a streamed title", func(m *Manager, _, other *session) {
			_, _, remote := previewTestPlay(m.now())
			other.cur.src = remote
			other.previewStall = m.now()
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s, _ := ownTestPlay(t, make([]byte, 100))
				_, other, _ := ownTestPlay(t, make([]byte, 100))
				other.id = "other"
				m.sessions[other.id] = other
				key := openedOwn(t, m)
				tc.change(m, s, other)
				if again, now, _ := m.OwnPreviews(previewTestInput); now != tc.now || again != key {
					t.Errorf("now %v, want %v; key %q", now, tc.now, again)
				}
				err := m.ownWork(t.Context(), s.cur, nil)
				if (err == nil) != tc.now {
					t.Errorf("work: %v", err)
				}
			})
		})
	}
}

// The worker makes a picture for each whole minute from the file alone.
func TestOwnPreviewWorker(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip(err)
	}
	for _, tc := range []struct {
		name   string
		index  core.KeyframeIndexSource
		stored bool // the facts come from a library scan
	}{{"film.mkv", core.KeyframeIndexMKVCues, false}, {"film.mp4", core.KeyframeIndexMP4STSS, false},
		{"film.mkv", core.KeyframeIndexMKVCues, true}, {"film.mp4", core.KeyframeIndexMP4STSS, true}} {
		t.Run(fmt.Sprintf("%s stored %v", tc.name, tc.stored), func(t *testing.T) {
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			const minutes = 4
			content := previewFixture(t, ffmpeg, tc.name, "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=1:duration=240", "-c:v", "libx264", "-preset", "ultrafast", "-g", "5", "-sc_threshold", "0")
			size := int64(len(content))
			info, err := transcode.ProbeSource(t.Context(), bytes.NewReader(content), size)
			if err != nil {
				t.Fatal(err)
			}
			points, index := containerIndexWithSource(t.Context(), bytes.NewReader(content), size)
			if index != tc.index {
				t.Fatalf("index %s", index)
			}
			if tc.stored {
				info = scannedFacts(t, tc.name, content)
			}
			info.Keyframes, info.KeyframesSource = keyframesOf(points), index
			m, s, _ := ownTestPlay(t, content)
			m.ctx = t.Context()
			g := s.cur
			g.info, g.ctx, g.token = *info, t.Context(), "testtoken"
			g.tmap = TimeMap{Size: size, Duration: info.Duration, Points: points}
			m.tokens = map[string]*generation{"play/" + g.token: g}
			mux := http.NewServeMux()
			mux.HandleFunc("/src/{session}/{token}", m.serveLoopback)
			loop := httptest.NewServer(mux)
			defer loop.Close()
			m.baseURL = loop.URL
			input := m.urlFor(g)
			var key string
			for key == "" {
				if key, _, _ = m.OwnPreviews(input); key == "" {
					time.Sleep(time.Millisecond)
				}
			}
			for tries := 0; tries < 2000 && tc.index == core.KeyframeIndexMP4STSS && g.infoSnapshot().Video().PreviewDecoderConfig == ""; tries++ {
				m.OwnPreviews(input)
				time.Sleep(time.Millisecond)
			}
			*info = g.infoSnapshot() // as the next report brings it
			idle := make(chan struct{}, 1)
			thumbs := transcode.NewThumbnails(transcode.ThumbOptions{FFmpeg: ffmpeg, CacheDir: t.TempDir(), OnDemand: true, Logger: m.log, Ahead: transcode.PreviewAhead{
				Spacing: 10 * time.Second, Held: m.HeldPreviews, HeldParts: m.HeldParts, HeldInput: m.HeldPreviewInput, Own: m.OwnPreviews, Playing: m.PreviewPlaying,
				Fetch: func(context.Context, string, time.Duration) (int, error) {
					t.Error("fetched for a local file")
					return 0, core.ErrPreviewFull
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
			made := func() (n int) {
				sheet, _ := thumbs.TrickplaySheetSnapshot(key, info.Duration, 0, 6*minutes)
				for i, cell := range sheet.Cells {
					if len(cell) != 0 {
						n++
						if i%6 != 0 {
							t.Errorf("a picture for mark %d", i)
						}
					}
				}
				return n
			}
			for made() != minutes { // a slow test machine makes the file rest
				<-idle
				if made() == 0 && tc.index == core.KeyframeIndexMP4STSS && info.Video().PreviewDecoderConfig == "" {
					t.Fatal("no pictures")
				}
			}
			_ = thumbs.Close()
			if g.own.runs != nil {
				t.Error("the last picture's bytes stay in memory")
			}
		})
	}
}

// scannedFacts are what a library scan stores about a film.
func scannedFacts(t *testing.T, name string, content []byte) *core.MediaInfo {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	probed, err := transcode.ProbeFile(t.Context(), ffprobe, path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(probed)
	if err != nil {
		t.Fatal(err)
	}
	info := new(core.MediaInfo)
	if err := json.Unmarshal(raw, info); err != nil {
		t.Fatal(err)
	}
	return info
}

// The search reads the file within the limits for local files, and a broken
// one doesn't end the play's previews by an error.
func TestOwnMP4Setup(t *testing.T) {
	ftyp, moov := setupBox("ftyp", make([]byte, 16)), setupBox("moov", setupTrack("vide", setupStsd()))
	for _, tc := range []struct {
		name  string
		film  []byte
		found bool
	}{
		{"at the end", slices.Concat(ftyp, setupBox("mdat", make([]byte, 300<<10)), moov), true},
		{"a moov beyond the end", slices.Concat(ftyp, longBox("moov", 1<<40, moov...)), false},
		{"none", slices.Concat(ftyp, setupBox("mdat", make([]byte, 300<<10))), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, s, _ := ownTestPlay(t, tc.film)
				g := s.cur
				g.info.KeyframesSource = core.KeyframeIndexMP4STSS
				g.info.Keyframes[0].SampleSize = 100
				g.info.Streams = []core.StreamInfo{{Type: "video", Codec: "h264", StreamIdentifier: "1", Width: 320, Height: 180, PixelFormat: "yuv420p"}}
				openedOwn(t, m)
				for range 20 { // reports; a slow test machine makes the file rest
					time.Sleep(10 * time.Second)
					m.OwnPreviews(previewTestInput)
				}
				synctest.Wait()
				if got := g.infoSnapshot().Video().PreviewDecoderConfig != ""; got != tc.found || !tc.found && !g.preview.setup.over.Load() || s.ownPreviewsOver.Load() {
					t.Errorf("found %v, search over %v, previews over %v", got, g.preview.setup.over.Load(), s.ownPreviewsOver.Load())
				}
			})
		})
	}
}

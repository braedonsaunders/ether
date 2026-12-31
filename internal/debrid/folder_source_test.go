package debrid

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

// folderRig is a service at home with one film, and an engine that reads it.
type folderRig struct {
	*testing.T
	engine *Engine
	film   atomic.Pointer[[]byte]
	asked  atomic.Int64
	refuse atomic.Int64 // status instead of the film
	file   webfolder.File
	logs   *folderLog
}

type folderLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *folderLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *folderLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

const folderFilmSize = 400 * testBlock

func newFolderRig(t *testing.T) *folderRig {
	r := &folderRig{T: t, logs: &folderLog{}}
	r.put(1)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.asked.Add(1)
		if status := r.refuse.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		if user, password, _ := req.BasicAuth(); user != "me" || password != folderPassword || req.URL.Path != "/dav/far/away.mkv" {
			http.Error(w, "who?", http.StatusUnauthorized)
			return
		}
		http.ServeContent(w, req, "x.mkv", time.Time{}, bytes.NewReader(*r.film.Load()))
	}))
	t.Cleanup(home.Close)
	log := slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := newHarness(t, 1)
	r.engine = NewEngine(h.svc, EngineOptions{Cache: newMemCache(), BlockSize: testBlock, HedgeDelay: -1, Logger: log})
	t.Cleanup(func() { _ = r.engine.Close() })
	address, err := webfolder.Parse(home.URL+"/dav", "me", folderPassword)
	if err != nil {
		t.Fatal(err)
	}
	r.file = webfolder.File{Grant: webfolder.Grant{Address: address, Number: 1}, Rel: "far/away.mkv", Name: "Film (1999).mkv", ReleaseID: "local:1:7", Size: folderFilmSize, Identity: core.FileIdentity{MtimeNS: 1},
		Open: func(context.Context) (core.MediaSource, error) { return nil, core.ErrNotAvailable }}
	return r
}

// put gives the service a film that has the same start as every other one.
func (r *folderRig) put(seed byte) {
	film := make([]byte, folderFilmSize)
	for i := range film {
		film[i] = byte(i % 251)
		if i >= 2*testBlock {
			film[i] += seed
		}
	}
	r.film.Store(&film)
}

func (r *folderRig) open() *FolderSource {
	r.Helper()
	src, err := r.engine.OpenFolder(r.Context(), r.file)
	if err != nil {
		r.Fatal(err)
	}
	return src
}

func (r *folderRig) reads(src *FolderSource, off int64) {
	r.Helper()
	got := make([]byte, 100)
	if _, err := src.ReadAtContext(r.Context(), got, off); err != nil {
		r.Fatal(err)
	}
	if want := (*r.film.Load())[off:][:100]; !bytes.Equal(got, want) {
		r.Errorf("other bytes at %d", off)
	}
}

// A film from the address is the folder's film for the player and for everything
// that is remembered of it, and nobody learns where it came from.
func TestFolderFilmStaysTheFoldersFilm(t *testing.T) {
	r := newFolderRig(t)
	identity := core.FileIdentity{Device: 1, Inode: 2, Size: folderFilmSize, MtimeNS: 3}
	r.file.Identity = identity
	src := r.open()
	r.reads(src, 20*testBlock+5)
	if src.Name() != "Film (1999).mkv" || src.PlaybackFilename() != "Film (1999).mkv" || src.ReleaseID() != "local:1:7" || src.Size() != folderFilmSize {
		t.Errorf("the film is %q %q %q %d", src.Name(), src.PlaybackFilename(), src.ReleaseID(), src.Size())
	}
	var plain core.MediaSource = src
	for what, ok := range map[string]bool{
		"its link":           is[core.DirectURLSource](plain),
		"its service":        is[core.OriginSource](plain),
		"the link's version": is[core.LinkedSource](plain),
		"a payload to store": is[interface {
			AddonResumePayload() (Payload, <-chan struct{})
		}](plain),
		"downloads that count":     is[core.DownloadCounter](plain), // as Usenet's do
		"another try by itself":    is[core.DirectPlayRetrier](plain),
		"a server's refusal":       is[core.RefusingSource](plain),
		"a server's silence":       is[core.SilentSource](plain),
		"why a link isn't offered": is[interface{ MediaRelayReason() string }](plain),
	} {
		if ok {
			t.Errorf("a film of a folder has %s", what)
		}
	}
	if !core.ReadsAddress(plain) || core.ReadsOwnFile(src.ReleaseID(), plain) || src.FileIdentity() != identity {
		t.Error("the film doesn't tell that it is read from the address")
	}
	if core.SourceRevision(&core.PlaySession{Key: 9, Source: plain}) == "" {
		t.Error("the film has no revision")
	}
	if err := src.Close(); err != nil {
		t.Error(err)
	}
	if logs := r.logs.String(); strings.Contains(logs, folderPassword) || strings.Contains(logs, "Authorization") {
		t.Errorf("the login is in the log: %s", logs)
	}
}

func is[T any](src core.MediaSource) bool { _, ok := src.(T); return ok }

// Another version of the file may have the same size and the same start. What is
// kept of the older one is never played.
func TestFolderFilmOfAnotherVersionIsReadAnew(t *testing.T) {
	r := newFolderRig(t)
	const far = 20*testBlock + 5
	first := r.open()
	r.reads(first, far)
	r.put(2)
	r.file.Identity.MtimeNS = 2
	second := r.open() // the first play still goes on
	r.reads(second, far)
	for _, src := range []*FolderSource{first, second} {
		if err := src.Close(); err != nil {
			t.Error(err)
		}
	}
	r.put(3)
	r.file.Identity.MtimeNS = 3
	third := r.open()
	r.reads(third, far)
	_ = third.Close()
}

// When the owner changes the address, its login is not sent any more, and no
// other play joins the source.
func TestFolderFilmStopsWithItsSetting(t *testing.T) {
	r := newFolderRig(t)
	var change context.CancelFunc
	r.file.Grant.Until, change = context.WithCancel(t.Context())
	src := r.open()
	defer src.Close()
	r.reads(src, 5*testBlock)
	if core.AddressEnded(src) {
		t.Error("the address has ended by itself")
	}
	change()
	if n, err := src.ReadAtContext(t.Context(), make([]byte, 100), 200*testBlock); err == nil {
		t.Errorf("read %d bytes with an address that was taken away", n)
	}
	if !core.AddressEnded(src) {
		t.Error("the address goes on after it was taken away")
	}
	other := newFolderRig(t)
	other.file.Grant.Until = r.file.Grant.Until
	if late, err := other.engine.OpenFolder(t.Context(), other.file); !errors.Is(err, webfolder.Changed) || late != nil || other.asked.Load() != 0 {
		t.Errorf("%v, the address was asked %d times after it was taken away", err, other.asked.Load())
	}
	r.file.Grant.Number, r.file.Grant.Until = 2, nil // the same address once more
	again := r.open()
	defer again.Close()
	r.reads(again, 200*testBlock)
}

func TestFolderFilmBelowTheAddressOnly(t *testing.T) {
	r := newFolderRig(t)
	r.file.Rel = "../up.mkv"
	if src, err := r.engine.OpenFolder(t.Context(), r.file); err == nil || src != nil {
		t.Error("a name above the address was opened")
	}
}

// What the comparison with the folder has read is not asked for again.
func TestFolderFilmGivesItsHeadOn(t *testing.T) {
	r := newFolderRig(t)
	head := bytes.Repeat([]byte("head"), testBlock/4)
	r.file.Start = webfolder.LoadPiece(t.Context(), 0, testBlock, folderFilmSize, func(context.Context) (webfolder.Range, error) {
		return webfolder.Range{Body: io.NopCloser(bytes.NewReader(head)), Length: testBlock, Size: folderFilmSize}, nil
	})
	src := r.open()
	defer src.Close()
	want := append(bytes.Clone(head), (*r.film.Load())[testBlock:]...)
	for name, read := range map[string]func([]byte, int64) (int, error){
		"plain":      src.ReadAt,
		"play":       func(p []byte, off int64) (int, error) { return src.ReadAtContext(t.Context(), p, off) },
		"concurrent": func(p []byte, off int64) (int, error) { return src.ReadAtConcurrentContext(t.Context(), p, off) },
		"metadata":   func(p []byte, off int64) (int, error) { return src.ReadMetadataAtContext(t.Context(), p, off) },
	} {
		for _, at := range []int64{0, testBlock - 50, testBlock, 9 * testBlock} {
			got := make([]byte, 100)
			if n, err := read(got, at); n != 100 || err != nil || !bytes.Equal(got, want[at:][:100]) {
				t.Errorf("%s at %d: %d bytes, %v", name, at, n, err)
			}
		}
	}
}

// A service that refuses for good sends the film to the folder.
func TestFolderFilmGoesBackToItsFile(t *testing.T) {
	r := newFolderRig(t)
	var opened atomic.Int64
	r.file.Open = func(context.Context) (core.MediaSource, error) {
		opened.Add(1)
		return &folderFilmFile{r: r}, nil
	}
	src := r.open()
	r.reads(src, 5*testBlock)
	if !core.ReadsAddress(src) || core.AddressEnded(src) {
		t.Error("the film isn't read from the address")
	}
	r.refuse.Store(http.StatusServiceUnavailable)
	r.reads(src, 300*testBlock+9)
	r.reads(src, 200*testBlock)
	if core.ReadsAddress(src) || core.AddressEnded(src) || opened.Load() != 1 {
		t.Errorf("the film is still read from the address, the folder's file was opened %d times", opened.Load())
	}
	if _, ok := core.SourceNow(src).(*folderFilmFile); !ok {
		t.Errorf("the film is read from %T", core.SourceNow(src))
	}
	if err := src.Close(); err != nil {
		t.Error(err)
	}
	if logs := r.logs.String(); strings.Contains(logs, folderPassword) {
		t.Errorf("the login is in the log: %s", logs)
	}
}

// Thumbnails use the start and the end that are held, and load only what is missing.
func TestFolderFilmThumbnailsUseWhatIsHeld(t *testing.T) {
	const first, last = 4, 397 // the blocks between are missing
	r := newFolderRig(t)
	disk, err := segcache.Open(t.TempDir(), 1<<30, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if err := disk.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	cfg := r.engine.svc.Config()
	cfg.ReadAheadChunks = -1 // the play leaves the end alone
	r.engine.svc.UpdateConfig(cfg)
	r.engine = NewEngine(r.engine.svc, EngineOptions{Cache: disk, BlockSize: testBlock, HedgeDelay: -1, PreviewLinks: true, Logger: log})
	defer r.engine.Close()
	film := *r.film.Load()
	piece := func(from, to int64) *webfolder.Piece {
		p := webfolder.LoadPiece(t.Context(), from*testBlock, (to-from)*testBlock, folderFilmSize, func(context.Context) (webfolder.Range, error) {
			return webfolder.Range{Body: io.NopCloser(bytes.NewReader(film[from*testBlock:])), Length: (to - from) * testBlock, Size: folderFilmSize}, nil
		})
		p.Wait()
		return p
	}
	r.file.Start, r.file.Tail = piece(0, first), piece(last, 400)
	src := r.open()
	defer src.Close()
	held := func(from, to int64) {
		t.Helper()
		got := make([]byte, (to-from)*testBlock)
		if n, err := src.ReadHeldAtContext(t.Context(), got, from*testBlock); err != nil || !bytes.Equal(got, film[from*testBlock:to*testBlock]) {
			t.Errorf("blocks %d to %d: %d bytes, %v", from, to, n, err)
		}
		if n := src.HeldFrom(from*testBlock, (to-from)*testBlock); n != (to-from)*testBlock || !src.PreviewReserve(from*testBlock, to*testBlock) {
			t.Errorf("blocks %d to %d: %d bytes are here", from, to, n)
		}
	}
	held(0, first)
	held(last, 400)
	if err := disk.Pin(src.ReleaseID(), "playback:live"); err != nil {
		t.Fatal(err)
	}
	r.reads(src, 100*testBlock) // thumbnails need a film that is being watched
	awaitDisk(t, src.web.f)
	if n := src.HeldFrom(2*testBlock, 4*testBlock); n != 2*testBlock || src.PreviewReserve(2*testBlock, 6*testBlock) || src.HeldParts() < 7 {
		t.Errorf("%d bytes in a row, %d parts", n, src.HeldParts())
	}
	if _, err := src.ReadHeldAtContext(t.Context(), make([]byte, 3*testBlock), 2*testBlock); !errors.Is(err, core.ErrNotAvailable) {
		t.Errorf("a block that is missing: %v", err)
	}
	for _, tc := range []struct{ from, to, asks, bytes int64 }{
		{0, first, 0, 0}, {last, 400, 0, 0}, {2, 6, 1, 2 * testBlock}, {2, 6, 0, 0}, {395, 400, 1, 2 * testBlock},
	} {
		r.engine.previewPace.next = time.Time{}
		cost, err := src.FillPreview(t.Context(), tc.from*testBlock, (tc.to-tc.from)*testBlock)
		if err != nil || int64(cost.Requests) != tc.asks || cost.Received != tc.bytes {
			t.Errorf("blocks %d to %d: %+v, %v", tc.from, tc.to, cost, err)
		}
	}
	held(0, 6)
	held(395, 400)
}

type folderFilmFile struct {
	core.MediaSource
	r *folderRig
}

func (f *folderFilmFile) Close() error { return nil }
func (f *folderFilmFile) ReadAt(p []byte, off int64) (int, error) {
	return copy(p, (*f.r.film.Load())[off:]), nil
}

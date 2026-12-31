package playback

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestWebDAVServesRangesWithCurrentFileETag(t *testing.T) {
	const size = 10000
	h := newHarness(t, []*fakeRelease{mkv("A", size, time.Minute), mkv("B", size, time.Minute)}, []string{"A", "B"})
	caps := defaultCaps("mount")
	caps.Protocol = "webdav"
	open := func(release string) string {
		t.Helper()
		ps, err := h.m.PrepareSurface(context.Background(), friend, movieKey, caps, release, true)
		if err != nil {
			t.Fatal(err)
		}
		if !h.m.MarkSurfaceOpened(ps.ID) {
			t.Fatal("source did not open")
		}
		return ps.ID
	}
	get := func(id string, validators ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/webdav/file", nil)
		req.Header.Set("Range", "bytes=0-9")
		for _, validator := range validators {
			req.Header.Add("If-Range", validator)
		}
		req.Header.Set("If-None-Match", "*")
		w := httptest.NewRecorder()
		h.m.ServeRange(w, req, id)
		return w
	}
	a := open("A")
	actualSize, tagA, ok := h.m.WebDAVFileMetadata(a)
	if !ok || tagA == "" || actualSize != size {
		t.Fatalf("release A metadata = %d %q %t", actualSize, tagA, ok)
	}
	if res := get(a, tagA); res.Code != http.StatusPartialContent || res.Header().Get("ETag") != tagA || res.Body.String() != string(expected("A", 0, 10)) {
		t.Fatalf("matching If-Range status=%d headers=%v bytes=%d", res.Code, res.Header(), res.Body.Len())
	}
	h.m.Stop(a)
	reopened := open("A")
	if _, tag, ok := h.m.WebDAVFileMetadata(reopened); !ok || tag != tagA {
		t.Fatalf("reopened A tag=%q want=%q", tag, tagA)
	}
	h.m.Stop(reopened)
	b := open("B")
	_, tagB, ok := h.m.WebDAVFileMetadata(b)
	if !ok || tagB == "" || tagB == tagA {
		t.Fatalf("equal-sized replacement did not change the tag: %q -> %q", tagA, tagB)
	}
	for _, validators := range [][]string{{tagA}, {"W/" + tagB}, {tagB, tagA}, {""}, {"Wed, 21 Oct 2015 07:28:00 GMT"}} {
		res := get(b, validators...)
		if res.Code != http.StatusOK || res.Header().Get("Content-Range") != "" ||
			res.Header().Get("ETag") != tagB || res.Body.String() != string(expected("B", 0, size)) {
			t.Fatalf("If-Range=%q status=%d headers=%v bytes=%d", validators, res.Code, res.Header(), res.Body.Len())
		}
	}
}

func TestWebDAVETagRequiresConcreteFileRevision(t *testing.T) {
	s := &session{ident: identity{key: movieKey}}
	file := func(size int64, sourceHash string) *generation {
		return &generation{
			sess: s,
			src:  &fakeSource{rel: mkv("release", size, time.Minute)},
			res:  &core.Resolution{Release: core.Release{ID: "release", SourceHash: sourceHash}},
		}
	}
	_, unknown, ok := file(100, "").webDAVFileMetadata()
	if !ok || unknown != "" {
		t.Fatalf("unverified revision received a validator %q", unknown)
	}
	_, original, _ := file(100, "descriptor-a").webDAVFileMetadata()
	_, newRevision, _ := file(100, "descriptor-b").webDAVFileMetadata()
	_, newSize, _ := file(101, "descriptor-a").webDAVFileMetadata()
	if original == "" || newRevision == "" || newSize == "" || original == newRevision || original == newSize {
		t.Fatalf("validators for original, revised, resized file = %q, %q, %q", original, newRevision, newSize)
	}
}

// addressFilm is a film of a folder that is read from the folder's address.
type addressFilm struct {
	fakeSource
	ended bool
	file  core.MediaSource
	back  bool // the film is read from file
}

func (f *addressFilm) AddressEnded() bool { return f.ended }
func (f *addressFilm) LeaveAddress()      {}
func (f *addressFilm) ReadsAddress() bool { return !f.back }
func (f *addressFilm) FolderFile() core.MediaSource {
	if f.back {
		return f.file
	}
	return nil
}
func (f *addressFilm) OpenFile(context.Context) (core.MediaSource, error) {
	return f.file, nil
}
func (f *addressFilm) FileIdentity() core.FileIdentity {
	return core.FileIdentity{Device: 1, Inode: 2, Size: f.Size(), MtimeNS: 3}
}

// Rules for files on a disk or mount go by where the film is read, and its
// version by the folder's file.
func TestFilmFromAFolderAddress(t *testing.T) {
	src := &addressFilm{fakeSource: fakeSource{rel: mkv("local:1", 100, time.Minute)}}
	g := &generation{
		sess: &session{ident: identity{key: movieKey}}, src: src,
		res: &core.Resolution{Release: core.Release{ID: "local:1", GUID: "local-file:1", Protocol: "direct"}},
	}
	if g.ownFile() || g.waitsSilently() || !needsWarmBuffer(g.src) {
		t.Error("a film from the address is treated as a file on a disk")
	}
	if _, tag, ok := g.webDAVFileMetadata(); !ok || tag == "" {
		t.Errorf("no validator for the film: %q, %v", tag, ok)
	}
	src.file, src.back = &fakeSource{rel: src.rel}, true
	if !g.ownFile() || !g.waitsSilently() {
		t.Error("a film on the mount isn't treated as a file there")
	}
}

// A play joins a film that is open from an address only as long as the owner
// leaves the address as it is.
func TestPlayJoinsNoEndedAddress(t *testing.T) {
	var opened []*addressFilm
	h := newHarness(t, []*fakeRelease{mkv("local:1", 100, time.Minute)}, []string{"local:1"})
	h.m.deps.OpenResolution = func(context.Context, *core.Resolution) (core.MediaSource, error) {
		opened = append(opened, &addressFilm{fakeSource: fakeSource{rel: mkv("local:1", 100, time.Minute)}})
		return opened[len(opened)-1], nil
	}
	res := &core.Resolution{Release: core.Release{ID: "local:1"}, NZB: []byte("local-file:1")}
	open := func() core.MediaSource {
		t.Helper()
		src, err := h.m.openShared(t.Context(), res)
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	first, second := open(), open()
	if len(opened) != 1 {
		t.Fatalf("two plays opened the film %d times", len(opened))
	}
	opened[0].ended = true
	third, fourth := open(), open()
	if len(opened) != 2 || sharedInner(third) != core.MediaSource(opened[1]) || sharedInner(fourth) != sharedInner(third) {
		t.Errorf("after a change of the address the film was opened %d times", len(opened))
	}
	for _, src := range []core.MediaSource{first, second, third, fourth} {
		_ = src.Close()
	}
	if !opened[0].closed.Load() || !opened[1].closed.Load() || len(h.m.shared) != 0 {
		t.Error("a film stays open")
	}
}

// pointedFilm tells whether its last read in the background was for a picture that
// somebody points at.
type pointedFilm struct {
	*fakeSource
	pointed atomic.Bool
}

func (f *pointedFilm) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	f.pointed.Store(core.IsPointedPreview(ctx))
	return f.ReadAt(p, off)
}

func TestPointedPreviewsSayTheyAre(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("local:1", 4096, time.Minute)}, []string{"local:1"})
	ps := h.prepare(owner, movieKey, "pointed-preview")
	g, input := h.m.lookup(ps.ID).current(), h.m.InputURL(ps.ID)
	film := &pointedFilm{fakeSource: g.src.(*fakeSource)}
	g.src = film
	for _, want := range []bool{true, false} {
		ctx := t.Context()
		if want {
			ctx = core.WithPointedPreview(ctx)
		}
		link, done, err := h.m.PreviewInput(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(link)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		done()
		if err != nil || resp.StatusCode/100 != 2 || film.pointed.Load() != want {
			t.Errorf("pointed at %v: status %d, %v, read as %v", want, resp.StatusCode, err, film.pointed.Load())
		}
	}
}

// A download that asked for the folder doesn't read a play's film from the address, and
// the play keeps its own. Two such downloads share the folder's file.
func TestDownloadLeavesThePlayItsAddress(t *testing.T) {
	var opened []bool // from the folder
	h := newHarness(t, []*fakeRelease{mkv("local:1", 100, time.Minute)}, []string{"local:1"})
	h.m.deps.OpenResolution = func(ctx context.Context, _ *core.Resolution) (core.MediaSource, error) {
		opened = append(opened, core.FolderOnly(ctx))
		if core.FolderOnly(ctx) {
			return &fakeSource{rel: mkv("local:1", 100, time.Minute)}, nil
		}
		return &addressFilm{fakeSource: fakeSource{rel: mkv("local:1", 100, time.Minute)}}, nil
	}
	res := &core.Resolution{Release: core.Release{ID: "local:1"}, NZB: []byte("local-file:1")}
	open := func(ctx context.Context) core.MediaSource {
		t.Helper()
		src, err := h.m.openShared(ctx, res)
		if err != nil {
			t.Fatal(err)
		}
		return src
	}
	play := open(t.Context())
	download := core.WithFolderOnly(t.Context())
	first := open(download)
	second := open(context.WithValue(download, warmOpenWinnerKey{}, play))
	again, look := open(t.Context()), open(core.WithUnattendedMedia(t.Context()))
	if !slices.Equal(opened, []bool{false, true}) || core.ReadsAddress(sharedInner(first)) || sharedInner(first) != sharedInner(second) {
		t.Errorf("opened from the folder: %v", opened)
	}
	if sharedInner(again) != sharedInner(play) || sharedInner(look) != sharedInner(play) {
		t.Error("another play or a look at the film doesn't share the play's source")
	}
	for _, src := range []core.MediaSource{play, first, second, again, look} {
		_ = src.Close()
	}
	if len(h.m.shared) != 0 {
		t.Error("a film stays open")
	}
}

// Previews that another program stored go by the folder's file.
func TestStoredPreviewOfAFilmFromAnAddress(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("local:1", 100, time.Minute)}, []string{"local:1"})
	ps := h.prepare(owner, movieKey, "stored-preview")
	g, input := h.m.lookup(ps.ID).current(), h.m.InputURL(ps.ID)
	looks := func() (found bool) {
		return h.m.WithLocalFile(input, func(f *os.File) { found = f == os.Stdin }) && found
	}
	if h.m.StoredPreviewLifetime(input) != nil || looks() {
		t.Error("a film from elsewhere has stored previews")
	}
	g.src = &addressFilm{fakeSource: fakeSource{rel: g.src.(*fakeSource).rel}, file: openFile{&fakeSource{rel: mkv("local:1", 100, time.Minute)}}}
	if life := h.m.StoredPreviewLifetime(input); life == nil || life != g.ctx || h.m.LocalPreviewLifetime(input) != nil {
		t.Error("the film's stored previews are not looked for, or it is read like a file on a disk")
	}
	if !looks() {
		t.Error("the folder's file wasn't looked at")
	}
}

type openFile struct{ core.MediaSource }

func (openFile) LocalFile() *os.File { return os.Stdin }

// A look whether a title is there reads the folder itself.
func TestFileCheckReadsTheFolder(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("local:1", 100, time.Minute)}, []string{"local:1"})
	engine, folder := h.m.deps.Engine, false
	h.m.deps.OpenResolution = func(ctx context.Context, res *core.Resolution) (core.MediaSource, error) {
		folder = core.FolderOnly(ctx)
		return engine.Open(ctx, res.Release.ID, res.NZB)
	}
	if live, err := h.m.CheckFileAvailability(t.Context(), owner, movieKey, defaultCaps("check"), "local:1"); err != nil || !live || !folder {
		t.Errorf("there %v, %v, the folder only %v", live, err, folder)
	}
}

func TestDownloadsReadTheFolder(t *testing.T) {
	for _, tc := range []struct {
		caps core.ClientCaps
		want bool
	}{{core.ClientCaps{}, false}, {core.ClientCaps{Download: true}, true}, {core.ClientCaps{OriginalDownload: true}, true}} {
		if got := core.FolderOnly((&session{caps: tc.caps}).folderContext(t.Context())); got != tc.want {
			t.Errorf("download %v: only the folder %v", tc.caps.Download || tc.caps.OriginalDownload, got)
		}
	}
}

func TestWebDAVArticlePrefix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		fail    error
		want    int
		calls   int32
	}{
		{"verified", true, nil, 9000, 1},
		{"abort on corruption", true, core.ErrArticleCorrupt, 100, 1},
		{"disabled", false, nil, 9000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 1<<20, time.Minute)}, []string{"A"})
			src := &provisionalSource{early: 100, release: make(chan struct{}), fail: tc.fail}
			close(src.release)
			h.m.deps.Engine = &provisionalEngine{Engine: h.engine, source: src}
			cfg := h.m.config()
			cfg.Usenet.ServeArticlePrefix = tc.enabled
			h.m.SetConfig(cfg)
			caps := defaultCaps("mount")
			caps.Protocol = "webdav"
			ps, err := h.m.PrepareSurface(context.Background(), friend, movieKey, caps, "A", true)
			if err != nil {
				t.Fatal(err)
			}
			if !h.m.MarkSurfaceOpened(ps.ID) {
				t.Fatal("source did not open")
			}
			req := httptest.NewRequest(http.MethodGet, "/webdav/file", nil)
			req.Header.Set("Range", "bytes=1000-9999")
			rec := httptest.NewRecorder()
			var aborted any
			func() {
				defer func() { aborted = recover() }()
				h.m.ServeRange(rec, req, ps.ID)
			}()
			if (tc.fail != nil && aborted != http.ErrAbortHandler) || (tc.fail == nil && aborted != nil) {
				t.Fatalf("abort = %v, confirmation error: %v", aborted, tc.fail)
			}
			if rec.Code != http.StatusPartialContent || rec.Body.Len() != tc.want || src.calls.Load() != tc.calls {
				t.Fatalf("status %d, bytes %d, provisional reads %d", rec.Code, rec.Body.Len(), src.calls.Load())
			}
			if got, want := rec.Body.String(), string(expected("A", 1000, int64(tc.want))); got != want {
				t.Fatal("WebDAV served unexpected bytes")
			}
		})
	}
}

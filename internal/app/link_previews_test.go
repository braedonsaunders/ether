package app

import (
	"bytes"
	"cmp"
	"context"
	"image"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// linkedFilms plays what the scan has found.
type linkedFilms struct {
	ticketTestResolver
	a        *App
	releases map[core.RatingKey]core.Release
}

func (l linkedFilms) Resolve(ctx context.Context, q core.ResolveRequest) (*core.Resolution, error) {
	rel, ok := l.releases[q.Title.Key]
	if !ok || slices.Contains(q.Exclude, rel.ID) {
		return nil, core.ErrNotAvailable
	}
	payload, err := l.a.prepareLocalFile(ctx, rel)
	if err != nil {
		return nil, err
	}
	return &core.Resolution{Title: q.Title.Key, Release: rel, NZB: payload}, nil
}

// readingRunner makes a picture once it has read its input's first bytes.
type readingRunner struct {
	pictureRunner
	read chan []byte
}

func (r readingRunner) Run(ctx context.Context, cmd transcode.Command) error {
	if at := slices.Index(cmd.Args, "-i"); at >= 0 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cmd.Args[at+1], nil)
		if err == nil && req.URL.Scheme == "http" {
			req.Header.Set("Range", "bytes=0-15")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			head, _ := io.ReadAll(io.LimitReader(resp.Body, 16))
			resp.Body.Close()
			select {
			case r.read <- head:
			default:
			}
		}
	}
	return r.pictureRunner.Run(ctx, cmd)
}

// Two .strm files of a library go from the scan to their pictures: one that somebody
// points at, and one ahead of time from a piece that no play has loaded. Their server
// sends each request on. When it refuses one film, the other one waits as well.
func TestLibraryLinksGetPictures(t *testing.T) {
	t.Setenv("NO_PROXY", "link.example,one.example,two.example")
	const block, size = 1 << 20, 12 << 20
	film := make([]byte, size)
	for i := range film {
		film[i] = byte(i % 251)
	}
	var moved, refuses atomic.Bool
	var asked atomic.Int64 // at the last host, for pictures' pieces
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host == "link.example":
			http.Redirect(w, r, "http://one.example"+r.URL.Path, http.StatusFound)
			return
		case r.Host == "one.example" && moved.Load():
			http.Redirect(w, r, "http://two.example"+r.URL.Path, http.StatusFound)
			return
		case r.Host == "two.example":
			asked.Add(1)
		}
		if refuses.Load() {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("ETag", `"one"`)
		http.ServeContent(w, r, "film.mkv", time.Time{}, bytes.NewReader(film))
	}))
	defer srv.Close()
	service := debrid.NewService(config.Debrid{ReadAheadChunks: -1}, debrid.Options{Logger: quietLog(), DirectGuard: &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	}})
	defer service.Close()
	cache, err := segcache.Open(t.TempDir(), 1<<30, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	if err := cache.Account(t.Context()); err != nil {
		t.Fatal(err)
	}
	var later atomic.Int64
	engine := debrid.NewEngine(service, debrid.EngineOptions{Cache: cache, BlockSize: block, HedgeDelay: -1, Logger: quietLog(), PreviewLinks: true,
		Now: func() time.Time { return time.Now().Add(time.Duration(later.Load())) }})
	defer engine.Close()

	// The scan of a real folder.
	a := &App{db: store.OpenTest(t), debrid: service}
	svc := a.localMediaService()
	dir := t.TempDir()
	settled := time.Now().Add(-time.Hour)
	writeTimedFixtureFile(t, dir, "The Matrix (1999)/The Matrix (1999).strm", []byte("http://link.example/matrix.mkv\n"), settled)
	writeTimedFixtureFile(t, dir, "Fight Club (1999)/Fight Club (1999).strm", []byte("http://link.example/club.mkv\n"), settled)
	root, err := svc.CreateRoot(t.Context(), 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{Searcher: localClientsSearcher{}, SettleAge: time.Millisecond, Logger: quietLog()})
	defer runner.Close()
	if _, err := runner.ScanRoot(t.Context(), strconv.FormatInt(root.ID, 10)); err != nil {
		t.Fatal(err)
	}
	films := linkedFilms{a: a, releases: map[core.RatingKey]core.Release{}}
	var titles []core.Title
	for _, id := range []int64{603, 550} {
		rels, err := svc.LocalReleases(t.Context(), localmedia.IdentityFromIDs(core.IDs{TMDB: id}, "movie"), -1, 0)
		if err != nil || len(rels) != 1 {
			t.Fatalf("the scan found %+v, %v", rels, err)
		}
		films.releases[core.MovieKey(id)] = rels[0]
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", Runtime: time.Minute})
	}

	manager := func() *playback.Manager {
		m, err := playback.New(playback.Deps{Resolver: films, Engine: engine, Cache: cache, Catalog: policyTestCatalog{titles: titles}, Transcoder: stubKindTranscoder{}, Logger: quietLog(),
			SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
			NativeProbe: func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
				return &core.MediaInfo{Container: "mkv", Duration: 50 * time.Second, Size: src.Size(), KeyframesSource: core.KeyframeIndexMKVCues,
					Keyframes: []core.KeyframePoint{{Time: 0, Offset: 8 * block}},
					Streams:   []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, nil
			},
		}, config.Config{}, playback.Options{DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	caps := core.ClientCaps{VideoCodecs: []string{"h264"}, Containers: []string{"mkv"}}
	start := func(m *playback.Manager, title core.Title) *core.PlaySession {
		t.Helper()
		caps.ClientID = title.Key.String()
		ps, err := m.Prepare(t.Context(), &core.User{ID: 1}, title.Key, caps)
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	m := manager()
	first, second := start(m, titles[0]), start(m, titles[1])
	key := core.TrickplayCacheKey(first)
	if key == "" || core.TrickplayCacheKey(second) == key {
		t.Fatalf("the pictures of a link have no name of their own: %q", key)
	}
	if core.SourceRevision(first) != "" {
		t.Error("the link counts for more than thumbnails")
	}
	if again := core.TrickplayCacheKey(start(manager(), titles[0])); again != key {
		t.Errorf("the next play looks for %q, not %q", again, key)
	}

	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, image.NewGray(image.Rect(0, 0, 320, 180)), nil); err != nil {
		t.Fatal(err)
	}
	source := func(ps *core.PlaySession) core.PreviewSource {
		t.Helper()
		src, ok := ps.Source.(core.PreviewSource)
		if !ok || src.PreviewService() != "link.example:80" {
			t.Fatalf("%T is no source for pictures", ps.Source)
		}
		return src
	}
	src := source(first)
	if _, err := src.ReadAt(make([]byte, block), 0); err != nil {
		t.Fatal(err)
	}
	held := src.(core.HeldReaderAt)
	read := make(chan []byte, 8)
	piece := filepath.Join(t.TempDir(), "piece")
	thumbs := transcode.NewThumbnails(transcode.ThumbOptions{Runner: readingRunner{pictureRunner{frame.Bytes()}, read}, FFmpeg: "ffmpeg", OnDemand: true, Logger: quietLog(), CacheDir: t.TempDir(),
		PreviewInput: m.PreviewInput,
		// When a play can spare a request is playback's to say, and tested there.
		Ahead: transcode.PreviewAhead{Spacing: 10 * time.Second,
			MayWork:   func(*core.StreamInfo) bool { return true },
			HeldParts: func(string) int { return held.HeldParts() },
			Held: func(string) (func(time.Duration) bool, bool) {
				return func(time.Duration) bool { return held.HeldFrom(8*block, block) == block }, false
			},
			Fetch: func(ctx context.Context, _ string, _ time.Duration) (int, error) {
				cost, err := src.FillPreview(ctx, 8*block, block)
				if err != nil {
					t.Logf("%+v, %v", cost, err)
				}
				return cost.Requests, err
			},
			HeldInput: func(ctx context.Context, _ string, _ time.Duration) (string, func(), error) {
				data := make([]byte, block)
				if _, err := held.ReadHeldAtContext(ctx, data, 8*block); err != nil || !bytes.Equal(data, film[8*block:9*block]) {
					t.Errorf("the piece is not the film's: %v", err)
				}
				return piece, func() {}, os.WriteFile(piece, data, 0600)
			},
		}})
	defer thumbs.Close()
	picture := func(key string) bool {
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if data, ok := thumbs.TrickplayFrame(key, 0); ok && len(data) > 0 {
				return true
			}
		}
		return false
	}
	// Somebody points at the second film.
	thumbs.RequestTrickplay(t.Context(), core.TrickplaySource{ReleaseID: core.TrickplayCacheKey(second), InputURL: m.InputURL(second.ID), Info: second.Info,
		Request: &core.TrickplayRequest{Start: 0, Slots: 1}})
	if !picture(core.TrickplayCacheKey(second)) {
		t.Fatal("no picture for somebody who points at one")
	}
	if head := <-read; !bytes.Equal(head, film[:len(head)]) || len(head) == 0 {
		t.Errorf("the picture was made from %x", head)
	}
	// And the first one plays on.
	moved.Store(true)
	asked.Store(0)
	thumbs.EnsureTrickplay(t.Context(), core.TrickplaySource{ReleaseID: key, InputURL: m.InputURL(first.ID), Info: first.Info, AvailableUntil: time.Second})
	if !picture(key) {
		t.Fatal("no picture ahead of time")
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("%d requests for one piece", n)
	}
	refuses.Store(true)
	later.Store(int64(10 * time.Second))
	if cost, err := src.FillPreview(t.Context(), 10*block, block); cost.Requests != 2 || err == nil {
		t.Fatalf("refused: %+v, %v", cost, err)
	}
	refuses.Store(false)
	for _, at := range []time.Duration{5 * time.Minute, 11 * time.Minute} {
		later.Store(int64(at))
		cost, err := source(second).FillPreview(t.Context(), 10*block, block)
		if want := cmp.Compare(at, 10*time.Minute) > 0; (cost.Requests > 0) != want {
			t.Errorf("%v after the refusal the other film's: %+v, %v", at, cost, err)
		}
	}
}

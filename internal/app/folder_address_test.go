package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/webfolder"
)

type heardBytes struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (h *heardBytes) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.b.Write(p)
}

func (h *heardBytes) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.b.String()
}

// countedFilms counts how often a play looks for a copy.
type countedFilms struct {
	linkedFilms
	looks, marks *atomic.Int64
}

func (c countedFilms) Resolve(ctx context.Context, q core.ResolveRequest) (*core.Resolution, error) {
	c.looks.Add(1)
	return c.linkedFilms.Resolve(ctx, q)
}
func (c countedFilms) MarkBad(context.Context, string, string) error { c.marks.Add(1); return nil }

// A film of a folder with a web address is read from there. When the service
// goes silent, or the owner takes the address away, the play goes on from the
// folder's file at the same byte: the same copy, without a search. The login is
// in nothing that is stored, logged or shown.
func TestPlayFromAFolderAddress(t *testing.T) {
	const size, password = 24 << 20, "correct-horse-battery"
	film := make([]byte, size)
	for i := range film {
		film[i] = byte(i % 251)
	}
	var silent atomic.Bool
	var asked atomic.Int64
	silence := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if user, got, _ := r.BasicAuth(); user != "me" || got != password || !strings.HasPrefix(r.URL.Path, "/dav/") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if silent.Load() {
			select {
			case <-silence:
			case <-r.Context().Done():
			}
			return
		}
		http.ServeContent(w, r, "film.mkv", time.Time{}, bytes.NewReader(film))
	}))
	defer srv.Close()
	defer close(silence)

	said := &heardBytes{}
	log := slog.New(slog.NewJSONHandler(said, &slog.HandlerOptions{Level: slog.LevelDebug}))
	service := debrid.NewService(config.Debrid{}, debrid.Options{Logger: log})
	defer service.Close()
	cache, err := segcache.Open(t.TempDir(), 1<<30, log)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	engine := debrid.NewEngine(service, debrid.EngineOptions{Cache: cache, HedgeDelay: -1, Logger: log})
	defer engine.Close()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{db: store.OpenTest(t), cfg: cfg, log: log, debrid: service, media: engine}
	svc := a.localMediaService()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	settled := time.Now().Add(-time.Hour)
	files := map[int64]string{
		603: writeTimedFixtureFile(t, dir, "The Matrix (1999)/The Matrix (1999).mkv", film, settled),
		550: writeTimedFixtureFile(t, dir, "Fight Club (1999)/Fight Club (1999).mkv", film, settled),
	}
	root, err := svc.CreateRoot(t.Context(), 7, dir)
	if err != nil {
		t.Fatal(err)
	}
	runner := localmedia.NewRunner(svc, localmedia.RunnerOptions{Searcher: localClientsSearcher{}, SettleAge: time.Millisecond, Logger: log})
	defer runner.Close()
	if _, err := runner.ScanRoot(t.Context(), strconv.FormatInt(root.ID, 10)); err != nil {
		t.Fatal(err)
	}
	address, err := webfolder.Parse(srv.URL+"/dav", "me", password)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetAddress(t.Context(), root.ID, address); err != nil {
		t.Fatal(err)
	}

	var looks, marks atomic.Int64
	films := countedFilms{linkedFilms{a: a, releases: map[core.RatingKey]core.Release{}}, &looks, &marks}
	var titles []core.Title
	for _, id := range []int64{603, 550} {
		rels, err := svc.LocalReleases(t.Context(), localmedia.IdentityFromIDs(core.IDs{TMDB: id}, "movie"), -1, 0)
		if err != nil || len(rels) != 1 {
			t.Fatalf("the scan found %+v, %v", rels, err)
		}
		films.releases[core.MovieKey(id)] = rels[0]
		titles = append(titles, core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, Title: "Film", Runtime: time.Minute})
	}
	shown := &heardBytes{}
	m, err := playback.New(playback.Deps{Resolver: films, Engine: engine, Cache: cache, Catalog: policyTestCatalog{titles: titles}, Transcoder: stubKindTranscoder{}, Logger: log,
		SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
		OpenResolution: func(ctx context.Context, res *core.Resolution) (core.MediaSource, error) {
			return svc.OpenPlayGUID(ctx, res.Release.GUID, res.Release.ID)
		},
		Timeline: func(ev playback.TimelineEvent) { _ = json.NewEncoder(shown).Encode(ev) },
		NativeProbe: func(_ context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			return &core.MediaInfo{Container: "mkv", Duration: 50 * time.Second, Size: src.Size(),
				Streams: []core.StreamInfo{{Type: "video", Codec: "h264", Width: 1280, Height: 720}}}, nil
		},
	}, config.Config{}, playback.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	defer m.Subscribe(func(ev playback.Event) { _ = json.NewEncoder(shown).Encode(ev) })()

	play := func(title core.Title) *core.PlaySession {
		t.Helper()
		caps := core.ClientCaps{ClientID: title.Key.String(), VideoCodecs: []string{"h264"}, Containers: []string{"mkv"}}
		ps, err := m.Prepare(t.Context(), &core.User{ID: 1}, title.Key, caps)
		if err != nil {
			t.Fatal(err)
		}
		if !core.ReadsAddress(ps.Source) {
			t.Fatalf("the play doesn't read from the address: %T", ps.Source)
		}
		_ = json.NewEncoder(shown).Encode(ps)
		return ps
	}
	reads := func(ps *core.PlaySession, at int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, m.InputURL(ps.ID), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", at, at+1<<20-1))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if got, err := io.ReadAll(resp.Body); err != nil || !bytes.Equal(got, film[at:at+1<<20]) {
			t.Errorf("at %d: %d bytes, %v", at, len(got), err)
		}
	}
	open := func(file string) (n int) {
		if runtime.GOOS != "linux" {
			return -1
		}
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			if to, _ := os.Readlink("/proc/self/fd/" + fd.Name()); to == file {
				n++
			}
		}
		return n
	}
	goesOnFromTheFolder := func(ps *core.PlaySession, file string) {
		t.Helper()
		reads(ps, 12<<20)
		if core.ReadsAddress(ps.Source) || open(file) == 0 {
			t.Error("the play still reads from the address")
		}
		before := asked.Load()
		reads(ps, 18<<20)
		if n := asked.Load() - before; n != 0 {
			t.Errorf("the address was asked %d times after the play had left it", n)
		}
		if now, ok := m.Session(ps.ID); !ok || now.Resolution.Release.ID != ps.Resolution.Release.ID || now.Resolution.Release.GUID != ps.Resolution.Release.GUID {
			t.Error("the play has another copy")
		}
	}

	first := play(titles[0])
	reads(first, 0)
	if asked.Load() < 2 || open(files[603]) > 0 {
		t.Errorf("the address was asked %d times, the file is open on the mount %d times", asked.Load(), open(files[603]))
	}
	silent.Store(true)
	goesOnFromTheFolder(first, files[603])

	silent.Store(false)
	second := play(titles[1])
	reads(second, 0)
	if err := svc.SetAddress(t.Context(), root.ID, webfolder.Address{}); err != nil {
		t.Fatal(err)
	}
	goesOnFromTheFolder(second, files[550])

	if looks.Load() != 2 || marks.Load() != 0 {
		t.Errorf("two plays looked for a copy %d times and marked %d", looks.Load(), marks.Load())
	}
	for _, secret := range []string{password, base64.StdEncoding.EncodeToString([]byte("me:" + password)), "Authorization"} {
		for what, text := range map[string]string{"log": said.String(), "events": shown.String(), "database": everyRow(t, a)} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s has the login", what)
			}
		}
	}
}

// everyRow is the text of all that the test's database has.
func everyRow(t *testing.T, a *App) string {
	t.Helper()
	if store.DialectOf(a.db) != store.SQLite {
		return ""
	}
	rows, err := a.db.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil || len(tables) < 10 {
		t.Fatalf("%d tables, %v", len(tables), err)
	}
	var all strings.Builder
	for _, table := range tables {
		rows, err := a.db.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			continue // a virtual table of a missing module
		}
		columns, _ := rows.Columns()
		values, into := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		for rows.Next() {
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			for _, value := range values {
				if raw, ok := value.([]byte); ok {
					value = string(raw)
				}
				fmt.Fprintln(&all, value)
			}
		}
		_ = rows.Close()
	}
	if !strings.Contains(all.String(), "The Matrix (1999)") {
		t.Fatal("the search doesn't see the database")
	}
	return all.String()
}

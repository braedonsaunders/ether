package adapters_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

const releaseConsumer = "community.example.music"

func searchedRelease(t *testing.T, kr *adapters.KindResolver) core.SourceCandidate {
	t.Helper()
	res, err := kr.ResolveSourcesWithResult(t.Context(), releaseConsumer, core.SourceQuery{
		Kind: "indexer_search", Query: "Air Moon Safari", Category: "3000",
		Lookup: &core.SourceLookup{Type: "album", Fields: map[string]string{"title": "Moon Safari"}},
	})
	if err != nil || len(res.Candidates) != 1 {
		t.Fatalf("search = %+v, %v", res, err)
	}
	return res.Candidates[0]
}

// A source plugin that must fetch or build a release first answers pending
// from its files and open routes: Ether runs the job it names once for the
// release, says started meanwhile, and serves the finished file from the
// plugin's own cache.
func TestCategorySourcePreparesReleaseInItsOwnJob(t *testing.T) {
	env := newStreamTestEnv(t)
	cache, err := blobcache.Open(filepath.Join(t.TempDir(), "files"), blobcache.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	payload := bytes.Repeat([]byte("made-by-the-plugin-"), 1024)

	const pending = `{"pending":true,"retryInMs":1000,"job":"/ether/job/make","label":"Making it"}`
	var blob atomic.Value
	var jobs atomic.Int32
	payloads := make(chan json.RawMessage, 4)
	finish := make(chan struct{})
	rec := installCategorySource(t, env, "example.com", func(ctx context.Context, req plugins.Request) (plugins.Response, error) {
		made, _ := blob.Load().(string)
		switch req.Path {
		case "/ether/search":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[{"name":"Engine","ether":{"lazy":true,"id":"r1","releaseName":"Air - Moon Safari"}}]}`)}, nil
		case "/ether/job/make":
			jobs.Add(1)
			payloads <- req.Body
			select {
			case <-finish:
			case <-ctx.Done():
			}
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"done":true}`)}, nil
		case "/ether/files/r1":
			if made == "" {
				return plugins.Response{Status: 200, Body: json.RawMessage(pending)}, nil
			}
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"files":[{"path":"made.bin"}]}`)}, nil
		case "/ether/open/r1":
			if made == "" {
				return plugins.Response{Status: 200, Body: json.RawMessage(pending)}, nil
			}
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"blobRef":"` + made + `"}`)}, nil
		}
		return plugins.Response{Status: 404}, nil
	})
	kr := adapters.NewKindResolver(adapters.KindResolverDeps{Manager: env.mgr, Indexer: env.sources, Sources: env.sources, Resolver: env.res, Engine: env.media, Blobs: cache})
	cand := searchedRelease(t, kr)

	for range 2 {
		res, err := kr.ResolveSourcesWithResult(t.Context(), releaseConsumer, core.SourceQuery{Kind: "release_files", Candidate: &cand})
		if err != nil || !res.Started || len(res.Candidates) > 0 && len(res.Candidates[0].Files) > 0 {
			t.Fatalf("release_files while preparing = %+v, %v", res, err)
		}
	}
	if _, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin"); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("open while preparing: %v", err)
	}
	if got := string(<-payloads); got != `{"release":"r1"}` {
		t.Fatalf("job payload = %s", got)
	}

	library := cache.Namespace("pk-engine", blobcache.Quota{})
	cache.BindPluginLibrary(rec.ID, "pk-engine")
	ref, err := library.Put(t.Context(), "made.bin", bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	blob.Store(string(ref))
	close(finish)

	files, err := kr.ResolveSources(t.Context(), releaseConsumer, core.SourceQuery{Kind: "release_files", Candidate: &cand})
	if err != nil || len(files) != 1 || len(files[0].Files) != 1 {
		t.Fatalf("release_files once made = %+v, %v", files, err)
	}
	media, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(io.NewSectionReader(media, 0, media.Size()))
	_ = media.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("read %d bytes, %v; want %d", len(got), err, len(payload))
	}
	if jobs.Load() != 1 {
		t.Fatalf("the job ran %d times, want once", jobs.Load())
	}

	// Nor is a file that was evicted, when the plugin still names it.
	if gone, err := library.Delete(ref); err != nil || !gone {
		t.Fatalf("delete: %v, %v", gone, err)
	}
	if _, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin"); !errors.Is(err, core.ErrSourceUnavailable) || !errors.Is(err, kindstream.ErrPluginAnswer) {
		t.Fatalf("open of an evicted file: %v", err)
	}

	// Another plugin's cached file is never served in this plugin's name.
	other := cache.Namespace("pk-other", blobcache.Quota{})
	cache.BindPluginLibrary("community.example.other", "pk-other")
	foreign, err := other.Put(t.Context(), "private.bin", bytes.NewReader([]byte("someone else's")), 14)
	if err != nil {
		t.Fatal(err)
	}
	blob.Store(string(foreign))
	if _, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin"); !errors.Is(err, kindstream.ErrPluginAnswer) {
		t.Fatalf("open of another plugin's file: %v", err)
	}
}

// preparedSource is a source plugin whose release r1 is made by a job: the job
// reports that it runs, waits for finish or its own end, and saves the file.
type preparedSource struct {
	env     *streamTestEnv
	cache   *blobcache.Cache
	library *blobcache.Namespace
	id      string
	blob    atomic.Value
	started chan struct{}
	stopped chan error
	finish  chan struct{}
}

const preparedBody = "made by the plugin"

func newPreparedSource(t *testing.T) *preparedSource {
	t.Helper()
	cache, err := blobcache.Open(filepath.Join(t.TempDir(), "files"), blobcache.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	s := &preparedSource{
		env: newStreamTestEnv(t), cache: cache, library: cache.Namespace("pk-engine", blobcache.Quota{}),
		started: make(chan struct{}, 8), stopped: make(chan error, 8), finish: make(chan struct{}),
	}
	s.id = installCategorySource(t, s.env, "example.com", s.handle).ID
	cache.BindPluginLibrary(s.id, "pk-engine")
	return s
}

func (s *preparedSource) handle(ctx context.Context, req plugins.Request) (plugins.Response, error) {
	const pending = `{"pending":true,"retryInMs":1000,"job":"/ether/job/make"}`
	answer := func(body string) (plugins.Response, error) {
		return plugins.Response{Status: 200, Body: json.RawMessage(body)}, nil
	}
	made, _ := s.blob.Load().(string)
	if _, held := s.library.LookupKey("made.bin"); !held {
		made = ""
	}
	switch req.Path {
	case "/ether/search":
		return answer(`{"streams":[{"name":"Engine","ether":{"lazy":true,"id":"r1","releaseName":"Air - Moon Safari"}}]}`)
	case "/ether/job/make":
		s.started <- struct{}{}
		select {
		case <-s.finish:
		case <-ctx.Done():
			s.stopped <- ctx.Err()
			return plugins.Response{}, ctx.Err()
		}
		ref, err := s.library.Put(ctx, "made.bin", bytes.NewReader([]byte(preparedBody)), int64(len(preparedBody)))
		if err != nil {
			return plugins.Response{}, err
		}
		s.blob.Store(string(ref))
		return answer(`{"done":true}`)
	case "/ether/files/r1":
		if made == "" {
			return answer(pending)
		}
		return answer(`{"files":[{"path":"made.bin"}]}`)
	case "/ether/open/r1":
		if made == "" {
			return answer(pending)
		}
		return answer(`{"blobRef":"` + made + `"}`)
	}
	return plugins.Response{Status: 404}, nil
}

func (s *preparedSource) resolver(mgr *plugins.Manager) *adapters.KindResolver {
	return adapters.NewKindResolver(adapters.KindResolverDeps{Manager: mgr, Indexer: s.env.sources, Sources: s.env.sources, Resolver: s.env.res, Engine: s.env.media, Blobs: s.cache})
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func askFiles(t *testing.T, kr *adapters.KindResolver, cand core.SourceCandidate) (started bool, files int, err error) {
	t.Helper()
	res, err := kr.ResolveSourcesWithResult(t.Context(), releaseConsumer, core.SourceQuery{Kind: "release_files", Candidate: &cand})
	if len(res.Candidates) > 0 {
		files = len(res.Candidates[0].Files)
	}
	return res.Started, files, err
}

// waitUntilListed asks as a calling plugin does, until the file is there.
func waitUntilListed(t *testing.T, kr *adapters.KindResolver, cand core.SourceCandidate) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(5 * time.Millisecond) {
		started, files, err := askFiles(t, kr, cand)
		if err != nil || !started && files != 1 || time.Now().After(deadline) {
			t.Fatalf("release_files: started %v, %d files, %v", started, files, err)
		}
		if files == 1 {
			return
		}
	}
}

func readPrepared(t *testing.T, kr *adapters.KindResolver, cand core.SourceCandidate) {
	t.Helper()
	media, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer media.Close()
	if got, err := io.ReadAll(io.NewSectionReader(media, 0, media.Size())); err != nil || string(got) != preparedBody {
		t.Fatalf("read %q, %v", got, err)
	}
}

// Switching the source plugin off, or removing it, stops its job. The release
// is then unavailable to the calling plugin instead of being prepared for ever.
func TestReleasePreparationEndsWithItsPlugin(t *testing.T) {
	for name, end := range map[string]func(*plugins.Manager, string) error{
		"switched off": func(m *plugins.Manager, id string) error { return m.SetEnabled(context.Background(), id, false) },
		"removed":      func(m *plugins.Manager, id string) error { return m.Remove(context.Background(), id, false) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newPreparedSource(t)
			kr := s.resolver(s.env.mgr)
			cand := searchedRelease(t, kr)
			if started, _, err := askFiles(t, kr, cand); err != nil || !started {
				t.Fatalf("first ask: started %v, %v", started, err)
			}
			waitFor(t, s.started, "the job")
			if err := end(s.env.mgr, s.id); err != nil {
				t.Fatal(err)
			}
			if err := waitFor(t, s.stopped, "the job to stop"); !errors.Is(err, context.Canceled) {
				t.Fatalf("the job stopped with %v", err)
			}
			if started, files, err := askFiles(t, kr, cand); err == nil || started || files != 0 {
				t.Fatalf("release_files afterwards: started %v, %d files, %v", started, files, err)
			}
			if _, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin"); err == nil || errors.Is(err, core.ErrPreparing) {
				t.Fatalf("open afterwards: %v", err)
			}
			if len(s.started) != 0 {
				t.Fatal("the job started again")
			}
		})
	}
}

// A restart forgets the running job. The release can still be asked for: its
// job runs a second time, and a candidate from before the restart opens.
func TestReleasePreparationRunsAgainAfterARestart(t *testing.T) {
	s := newPreparedSource(t)
	before := s.resolver(s.env.mgr)
	cand := searchedRelease(t, before)
	if started, _, err := askFiles(t, before, cand); err != nil || !started {
		t.Fatalf("before the restart: started %v, %v", started, err)
	}
	waitFor(t, s.started, "the first job")

	mgr, err := plugins.New(plugins.Deps{DB: s.env.db, Registry: extend.New(), Tools: tools.NewCatalogue(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) {
		return &fakePluginRuntime{handler: s.handle}, nil
	})
	if err := mgr.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := s.resolver(mgr)
	if started, _, err := askFiles(t, after, cand); err != nil || !started {
		t.Fatalf("after the restart: started %v, %v", started, err)
	}
	waitFor(t, s.started, "the second job")

	// Both runs finish, as when two servers prepare the same release.
	close(s.finish)
	waitUntilListed(t, after, cand)
	readPrepared(t, after, cand)
	waitUntilListed(t, before, cand)
	readPrepared(t, before, cand)
}

// A finished file that was evicted is refused, and the plugin, asked again,
// makes it once more.
func TestReleasePreparationMakesAnEvictedFileAgain(t *testing.T) {
	s := newPreparedSource(t)
	close(s.finish)
	kr := s.resolver(s.env.mgr)
	cand := searchedRelease(t, kr)
	waitUntilListed(t, kr, cand)
	readPrepared(t, kr, cand)

	made := s.blob.Load().(string)
	if gone, err := s.library.Delete(blobcache.Ref(made)); err != nil || !gone {
		t.Fatalf("delete: %v, %v", gone, err)
	}
	if _, err := kr.OpenPluginReleaseFile(t.Context(), releaseConsumer, *cand.PluginRelease, "made.bin"); !errors.Is(err, core.ErrPreparing) {
		t.Fatalf("open of an evicted file: %v", err)
	}
	waitUntilListed(t, kr, cand)
	readPrepared(t, kr, cand)
	// An answer given just before the job finished can start it once more.
	if len(s.started) < 2 {
		t.Fatalf("the job ran %d times, want again after the eviction", len(s.started))
	}
}

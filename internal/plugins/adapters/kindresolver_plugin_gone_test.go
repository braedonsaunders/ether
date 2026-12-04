package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

const goneSourcePlugin = "community.example.gonesource"

// goneRig is one kind plugin track whose /resolve answers plugin releases of a
// fake source plugin. The source plugin's open route answers the status set in
// openStatus for a release id (200 with a media url when absent).
type goneRig struct {
	h      *kindTestHarness
	kr     *adapters.KindResolver
	viewer *core.Viewer
	item   core.KindItem

	mu         sync.Mutex
	openStatus map[string]int
	resolves   int
	answer     []string // release ids offered by /resolve, in order
}

func goneSource(id string) core.PlayableSource {
	return core.PlayableSource{
		ID: id, Pattern: "release", MIME: "audio/flac",
		Release: &core.ReleaseHint{Candidate: &core.SourceCandidate{
			Title:         "Release " + id,
			PluginRelease: &core.PluginReleaseRef{Plugin: goneSourcePlugin, ID: id},
		}},
	}
}

func newGoneRig(t *testing.T) *goneRig {
	t.Helper()
	g := &goneRig{openStatus: map[string]int{}, viewer: &core.Viewer{ID: 1, IsOwner: true}}
	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/flac")
		_, _ = w.Write([]byte("audio:" + r.URL.Path))
	}))
	t.Cleanup(mediaSrv.Close)
	httpClient := &http.Client{Transport: hostRewriteTransport{target: mediaSrv.URL, base: mediaSrv.Client().Transport}}
	g.h = newKindTestHarness(t, 0, httpClient)
	ctx := context.Background()
	g.h.rt.callContext = func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		switch {
		case req.Path == "/ether/health":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
		case req.Path == "/ether/v1/kinds/recordings/resolve":
			g.mu.Lock()
			g.resolves++
			ids := g.answer
			g.mu.Unlock()
			var resp core.KindResolveResponse
			for _, id := range ids {
				resp.Sources = append(resp.Sources, goneSource(id))
			}
			resp.TTLSec = 600
			raw, _ := json.Marshal(resp)
			return plugins.Response{Status: 200, Body: raw}, nil
		case strings.HasPrefix(req.Path, "/ether/files/"):
			id := strings.TrimPrefix(req.Path, "/ether/files/")
			g.mu.Lock()
			st := g.openStatus[id]
			g.mu.Unlock()
			if st != 0 {
				return plugins.Response{Status: st, Body: json.RawMessage(`{}`)}, nil
			}
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"files":[{"path":"a.flac","size":10}]}`)}, nil
		case strings.HasPrefix(req.Path, "/ether/open/"):
			id := strings.TrimPrefix(req.Path, "/ether/open/")
			g.mu.Lock()
			st := g.openStatus[id]
			g.mu.Unlock()
			if st != 0 {
				return plugins.Response{Status: st, Body: json.RawMessage(`{}`)}, nil
			}
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"url":"https://media.example/` + id + `.flac"}`)}, nil
		default:
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"items":[]}`)}, nil
		}
	}
	const pluginID = "community.example.gonekind"
	decl := recordingsKindDecl(true)
	decl["sync"] = map[string]any{"mode": "push"}
	installStudioManifest(t, g.h.mgr, map[string]any{
		"id": pluginID, "version": "1.0.0", "name": "Gone kind",
		"ether": map[string]any{
			"protocol": 1, "kind": "content", "summary": "Gone kind",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"catalog_provider", "kind_resolver"},
			"permissions":  map[string]any{"network": []string{"media.example"}},
			"strings":      map[string]any{"en": "i18n/en.json"},
			"contributes":  map[string]any{"mediaKinds": []map[string]any{decl}},
		},
	}, map[string][]byte{"i18n/en.json": []byte(`{"lib_name":"Gone"}`)})
	installStudioManifest(t, g.h.mgr, map[string]any{
		"id": goneSourcePlugin, "version": "1.0.0", "name": "Gone source",
		"ether": map[string]any{
			"protocol": 1, "kind": "source", "summary": "Gone source",
			"capabilities": []string{"stream_source"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"permissions":  map[string]any{"network": []string{"media.example"}},
			"contributes": map[string]any{"source": map[string]any{
				"class": "indexer", "search": map[string]any{"categories": []int{3000}},
			}},
		},
	}, nil)
	if _, err := g.h.mgr.HostFor(pluginID).KindUpsert(ctx, "recordings", []core.KindItem{
		{ID: "alb", Level: "album", Title: "Album"},
		{ID: "t1", Level: "track", ParentID: "alb", Index: 1, Title: "Track", Playable: true},
	}); err != nil {
		t.Fatalf("KindUpsert: %v", err)
	}
	g.kr = adapters.NewKindResolver(adapters.KindResolverDeps{
		Manager: g.h.mgr, Libraries: g.h.libs, Items: g.h.items, Blobs: g.h.blobs, Catalog: g.h.catalog,
		Engine: kindFailoverEngine{},
		HTTP:   httpClient, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(g.kr.Close)
	item, _, err := g.h.items.GetByExternal(ctx, pluginID, "recordings", "t1")
	if err != nil {
		t.Fatal(err)
	}
	g.item = item
	return g
}

func (g *goneRig) setStatus(id string, st int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.openStatus[id] = st
}

// press opens the track once and returns the bytes served.
func (g *goneRig) press(t *testing.T) string {
	t.Helper()
	m, err := g.kr.OpenKindExcluding(context.Background(), g.viewer, g.item.Key, nil, nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer m.Closer.Close()
	b, _ := io.ReadAll(io.NewSectionReader(m.ReaderAt, 0, m.Size))
	return string(b)
}

func (g *goneRig) resolveCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.resolves
}

// S1: 404 and 410 from a source plugin's open and files routes are plugin
// answers (and still source-unavailable); every other failure is transient.
func TestPluginReleaseGoneStatusIsPluginAnswer(t *testing.T) {
	g := newGoneRig(t)
	cand := core.SourceCandidate{PluginRelease: &core.PluginReleaseRef{Plugin: goneSourcePlugin, ID: "A"}}
	for _, tc := range []struct {
		status int
		gone   bool
	}{{404, true}, {410, true}, {500, false}, {502, false}, {429, false}, {503, false}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			g.setStatus("A", tc.status)
			_, oerr := g.kr.OpenReleaseSource(context.Background(), goneSource("A"))
			_, ferr := g.kr.ResolveSources(context.Background(), "community.example.gonekind", core.SourceQuery{Kind: "release_files", Candidate: &cand})
			for name, err := range map[string]error{"open": oerr, "files": ferr} {
				if err == nil {
					t.Fatalf("%s: no error", name)
				}
				if !errors.Is(err, core.ErrSourceUnavailable) {
					t.Fatalf("%s: %v is not ErrSourceUnavailable", name, err)
				}
				if got := errors.Is(err, kindstream.ErrPluginAnswer); got != tc.gone {
					t.Fatalf("%s: ErrPluginAnswer = %v, want %v (%v)", name, got, tc.gone, err)
				}
			}
		})
	}
}

// A source that answers 404 (the plugin no longer has the release) is a plugin
// answer: the fallback that opens in its place is not saved and the candidate
// list is dropped, so the next press calls /resolve again. A transient 502
// leaves the saved fallback in place and the next press reuses it.
func TestPluginGoneOpenDropsCandidatesButTransientKeepsThem(t *testing.T) {
	for _, tc := range []struct {
		status       int
		wantResolves int
	}{{404, 2}, {410, 2}, {502, 1}} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			g := newGoneRig(t)
			g.answer = []string{"A", "B"}
			g.setStatus("A", tc.status)
			for i := 0; i < 2; i++ {
				if got := g.press(t); got != "audio:/B.flac" {
					t.Fatalf("press %d served %q, want B", i+1, got)
				}
			}
			if n := g.resolveCalls(); n != tc.wantResolves {
				t.Fatalf("resolve calls after two presses = %d, want %d", n, tc.wantResolves)
			}
		})
	}
}

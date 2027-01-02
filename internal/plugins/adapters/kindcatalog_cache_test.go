package adapters_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func cacheOnlyManifest(id, version string, withLibrary bool) map[string]any {
	kind := recordingsKindDecl(withLibrary)
	delete(kind, "sync")
	delete(kind["browse"].(map[string]any), "liveSearch")
	return map[string]any{
		"id":      id,
		"version": version,
		"name":    "Recordings finder",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Finds field recordings",
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"capabilities": []string{"kind_resolver"},
			"strings":      map[string]any{"en": "i18n/en.json"},
			"contributes":  map[string]any{"mediaKinds": []map[string]any{kind}},
		},
	}
}

var cacheOnlyFiles = map[string][]byte{"i18n/en.json": []byte(`{"lib_name":"Field Recordings"}`)}

func TestKindWithoutLibraryKeepsItsOwnCache(t *testing.T) {
	h := newKindTestHarness(t, 0, nil)
	ctx := t.Context()
	const id = "community.example.finder"
	const key = "pc_community.example.finder_recordings"
	put, open, _ := h.blobs.HostBackends(h.catalog.QuotaFor)
	held := func(ref string) bool {
		f, err := open(ctx, id, ref)
		if err == nil {
			_ = f.Close()
		}
		return err == nil
	}

	installStudioManifest(t, h.mgr, cacheOnlyManifest(id, "1.0.0", false), cacheOnlyFiles)
	if !h.catalog.OwnsCacheLibrary(id, key) {
		t.Fatal("a kind without a library cannot use its cache")
	}
	if _, err := os.Stat(filepath.Join(h.blobDir, key)); !os.IsNotExist(err) {
		t.Fatalf("installing created a cache folder before a file was saved: %v", err)
	}
	if libs, err := h.libs.List(ctx); err != nil || len(libs) != 2 {
		t.Fatalf("a kind without a library added one: %+v %v", libs, err)
	}
	ref, err := put(ctx, id, key, "list.json", strings.NewReader("where things are"))
	if err != nil {
		t.Fatal(err)
	}

	// A second catalogue over the same stores is what a restart builds.
	again := adapters.AttachKindCatalog(ctx, adapters.KindCatalogDeps{
		Manager: h.mgr, Libraries: h.libs, Items: h.items, Blobs: h.blobs, BlobDir: h.blobDir,
	})
	if !again.OwnsCacheLibrary(id, key) || !held(ref) {
		t.Fatal("the cache was lost over a restart")
	}

	if err := h.mgr.Remove(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if h.catalog.OwnsCacheLibrary(id, key) || held(ref) {
		t.Fatal("removing the plugin left its cached files")
	}
}

// Two ids that give one library key still get a cache each: without a library
// the key is made so that it can't be equal.
func TestCachesOfSimilarPluginIDsStayApart(t *testing.T) {
	const first, second = "community.example.field-finder", "community.example.field.finder"
	if core.PluginLibraryKey(first, "recordings") != core.PluginLibraryKey(second, "recordings") {
		t.Fatal("the library keys no longer collide")
	}
	h := newKindTestHarness(t, 0, nil)
	installStudioManifest(t, h.mgr, cacheOnlyManifest(first, "1.0.0", false), cacheOnlyFiles)
	installStudioManifest(t, h.mgr, cacheOnlyManifest(second, "1.0.0", false), cacheOnlyFiles)
	mine, theirs := "pc_"+first+"_recordings", "pc_"+second+"_recordings"
	if !h.catalog.OwnsCacheLibrary(first, mine) || !h.catalog.OwnsCacheLibrary(second, theirs) || h.catalog.OwnsCacheLibrary(second, mine) {
		t.Fatal("the two plugins don't have a cache each")
	}
	put, open, _ := h.blobs.HostBackends(h.catalog.QuotaFor)
	ref, err := put(t.Context(), first, mine, "list.json", strings.NewReader("where things are"))
	if err != nil {
		t.Fatal(err)
	}
	if f, err := open(t.Context(), second, ref); err == nil {
		_ = f.Close()
		t.Fatal("the second plugin opens the first one's file")
	}
}

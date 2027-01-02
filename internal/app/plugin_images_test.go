package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
)

type indexerProbeCache struct{ adapters.MediaProbeCache }

func (indexerProbeCache) CachedProbeByKeys([]string) (core.MediaInfo, bool) {
	return core.MediaInfo{Size: 123}, true
}

func TestPluginImageAndProbeBesideIndexer(t *testing.T) {
	ctx := frontend.WithPluginImageMemo(t.Context())
	mgr, err := plugins.New(plugins.Deps{
		DB:            store.OpenTest(t),
		Registry:      extend.New(),
		IsLeader:      func() bool { return true },
		IsIndexerHost: func(host, port string) bool { return newznab.ServesAt("http://localhost:9696", host, port) },
	})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio",
		Manifest: []byte(`{
			"id":"community.example.porttest","version":"1.0.0","name":"Media",
			"ether":{"protocol":1,"kind":"extension","summary":"Media probe",
				"runtime":{"kind":"hosted","entry":"plugin.js"},"capabilities":[],
				"permissions":{"network":["127.0.0.1"],"media":"probe"}}}`),
		Files: map[string][]byte{"plugin.js": []byte("// noop")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{
		AcceptAddedPermissions: true,
		Grants:                 plugins.Grants{LocalHosts: []string{"127.0.0.1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	images := pluginImages{app: &App{pluginsRT: &pluginRuntime{mgr: mgr}}}
	viewer := &core.Viewer{ID: 1, IsOwner: true}
	resolver := adapters.NewKindResolver(adapters.KindResolverDeps{Manager: mgr, ProbeCache: indexerProbeCache{}})
	// Reuse one image memo and a warm probe cache across both ports.
	for _, port := range []string{"8080", "9696"} {
		raw := "http://127.0.0.1:" + port + "/media"
		t.Run("image/"+port, func(t *testing.T) {
			got, err := images.AuthorizePluginImage(ctx, viewer, rec.ID, frontend.PluginImagePrefix+raw)
			if port == "8080" {
				if err != nil || got != raw {
					t.Fatalf("image %q: %v", got, err)
				}
			} else if !errors.Is(err, core.ErrUnauthorized) || !strings.Contains(err.Error(), "indexer") {
				t.Fatalf("image denial: %v", err)
			}
		})
		t.Run("probe/"+port, func(t *testing.T) {
			got, err := resolver.ProbeMedia(ctx, rec.ID, core.PlayableSource{Pattern: "range", URL: raw})
			if port == "8080" {
				if err != nil || got.SizeBytes != 123 {
					t.Fatalf("probe %+v: %v", got, err)
				}
			} else if !errors.Is(err, plugins.ErrPermissionDenied) || !strings.Contains(err.Error(), "indexer") {
				t.Fatalf("probe denial: %v", err)
			}
		})
	}
}

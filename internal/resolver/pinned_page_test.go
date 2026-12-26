package resolver

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The first page of a film whose copy the owner has pinned names that copy in
// every app, though no search for the film is remembered.
func TestAPinnedCopyIsNamedOnTheFirstPage(t *testing.T) {
	for _, protocol := range []string{"jellyfin", "emby", "silo", "plex", "vela"} {
		t.Run(protocol, func(t *testing.T) {
			ctx := t.Context()
			cfg := config.Defaults("")
			cfg.Resolver.OneVersionPerResolution = false
			cfg.Resolver.SameQualityAlternatives = 1
			svc := New(&fakeIndexer{}, fakeHealth{}, store.OpenTest(t), cfg, Options{})
			defer svc.Close()
			title := matrixTitle()
			pinned := core.Release{
				ID: "pinned-sd", Indexer: "idx", Protocol: core.ProtocolUsenet, Size: 700 << 20,
				Name: "The.Signal.1999.web.h264-GRP9",
				Info: core.ReleaseInfo{Title: "The Signal", Year: 1999, Source: core.SourceWEBDL, VideoCodec: "h264", Group: "GRP9"},
			}
			if _, err := svc.Pin(ctx, title.Key, title.Title, pinned, "owner"); err != nil {
				t.Fatal(err)
			}
			req := core.ResolveRequest{Title: title, User: &core.User{ID: 1, Username: "viewer"}, Client: core.ClientCaps{Protocol: core.Protocol(protocol)}}
			page := core.WithColdDetail(core.WithLocalResponse(ctx), title.Key)
			versions, err := svc.VersionSlots(page, req, core.MaxVariants, true)
			if err != nil || len(versions) == 0 {
				t.Fatalf("versions = %+v, %v", versions, err)
			}
			if auto := versions[0]; !auto.Auto || auto.Release.ID != pinned.ID {
				t.Fatalf("the first entry is %q %q, want the pinned copy", auto.ID, auto.Release.Name)
			}
		})
	}
}

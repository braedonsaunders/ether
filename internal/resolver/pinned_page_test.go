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

// The first page lists an empty row for a second copy. When the search has found none, the
// row goes. When it has found one, the row carries it.
func TestAnEmptyRowGoesWhenTheSearchFindsNoSecondCopy(t *testing.T) {
	first := core.Release{
		ID: "first", Indexer: "idx", Protocol: core.ProtocolUsenet, Size: 4 << 30, Name: "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP3",
		Info: core.ReleaseInfo{Title: "The Signal", Year: 1999, Height: 1080, Source: core.SourceWEBDL, VideoCodec: "h264", AudioCodec: "eac3", Channels: "5.1", Group: "GRP3"},
	}
	second := first
	second.ID, second.Name, second.Size, second.Info.Group = "second", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP4", 5<<30, "GRP4"
	for _, protocol := range []core.Protocol{"jellyfin", "emby", "silo"} {
		for name, found := range map[string][]core.Release{"one copy": {first}, "two copies": {first, second}} {
			t.Run(string(protocol)+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				cfg := config.Defaults("")
				cfg.Resolver.OneVersionPerResolution = false
				cfg.Resolver.SameQualityAlternatives = 1
				svc := New(&fakeIndexer{releases: found}, fakeHealth{}, store.OpenTest(t), cfg, Options{})
				defer svc.Close()
				title := matrixTitle()
				if _, err := svc.Pin(ctx, title.Key, title.Title, first, "owner"); err != nil {
					t.Fatal(err)
				}
				req := core.ResolveRequest{Title: title, User: &core.User{ID: 1, Username: "viewer"}, Client: core.ClientCaps{Protocol: protocol}}
				look := func() []core.ReleaseVariant {
					t.Helper()
					page := core.WithColdDetail(core.WithLocalResponse(ctx), title.Key)
					if _, err := svc.VersionSlots(page, req, core.MaxVariants, true); err != nil {
						t.Fatal(err)
					}
					svc.bgWG.Wait() // the page is brought up to date behind the first answer
					versions, err := svc.VersionSlots(page, req, core.MaxVariants, true)
					if err != nil {
						t.Fatal(err)
					}
					return versions
				}
				if v := look(); len(v) != 2 || v[0].Release.ID != "first" || v[1].Release.ID != v[1].ID {
					t.Fatalf("before the search: %+v, want the pinned copy and an empty row", v)
				}
				if _, err := svc.search(ctx, svc.titleSearchRequest(title)); err != nil {
					t.Fatal(err)
				}
				v := look()
				if len(v) != len(found) || v[0].Release.ID != "first" || len(v) == 2 && v[1].Release.ID != "second" {
					t.Fatalf("after the search: %+v, want %d copies", v, len(found))
				}
			})
		}
	}
}

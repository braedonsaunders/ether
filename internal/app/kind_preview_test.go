package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/segcache"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

type oneNZB struct {
	core.Indexer
	nzb []byte
}

func (o oneNZB) FetchNZB(context.Context, core.Release) ([]byte, error) { return o.nzb, nil }

// A play that the kind resolver opens reaches the news server for its thumbnails
// through all that is wrapped around the source. What a thumbnail meets there is not
// held against the release.
func TestKindPlayFillsPreviewsFromUsenet(t *testing.T) {
	ctx := t.Context()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := setupTestAppWith(t, true, Options{fixtureDisableAvailability: true})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	const plugin, link = "community.example.clips", "https://indexer.example/film.nzb"
	preview, err := a.pluginsRT.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: []byte(`{"id":"` + plugin + `","version":"1.0.0","name":"Clips",
		"ether":{"protocol":1,"kind":"content","summary":"Clips","runtime":{"kind":"hosted","entry":"dist/plugin.js"},
		"capabilities":["catalog_provider","kind_resolver"],"permissions":{"network":["indexer.example"]},"contributes":{"mediaKinds":[{
			"key":"clip","label":"Clips","media":"video","library":{"name":"Clips"},
			"levels":[{"key":"video","label":"Video","playable":true}],"sync":{"mode":"push"}}]}}}`),
		Files: map[string][]byte{"dist/plugin.js": []byte(`function handle(req) {
			if (req.path.indexOf("/resolve") < 0) return {status: 200, body: {status: "ok"}};
			return {status: 200, body: {ttlSec: 600, sources: [{id: "v", pattern: "release", mime: "video/x-matroska", release: {nzbUrl: "` + link + `"}}]}};
		}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.pluginsRT.pluginitems.UpsertItems(ctx, plugin, "clip", []core.KindItem{{ID: "v", Level: "video", Title: "Film", Playable: true}}); err != nil {
		t.Fatal(err)
	}
	item, _, err := a.pluginsRT.pluginitems.GetByExternal(ctx, plugin, "clip", "v")
	if err != nil {
		t.Fatal(err)
	}

	const part = 50_000
	film := make([]byte, 40*part)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(film)
	copy(film, []byte{0x1a, 0x45, 0xdf, 0xa3})
	news := nntptest.Start(t, nntptest.Options{})
	posted, err := news.Post(map[string][]byte{"film.mkv": film}, part, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := usenet.New([]config.UsenetProvider{news.Provider("news", 8)}, usenet.Options{Logger: log})
	t.Cleanup(func() { fetcher.Close() })
	disk, err := segcache.Open(t.TempDir(), 1<<30, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { disk.Close() })
	if err := disk.Account(ctx); err != nil {
		t.Fatal(err)
	}
	engine := stream.New(fetcher, disk, stream.Options{HotBufferBytes: 1, ReadAheadMin: 1, ReadAheadMax: 1, FillPreviews: true}, log)
	t.Cleanup(func() { engine.Close() })
	rt := a.pluginsRT
	rt.kindResolver = adapters.NewKindResolver(adapters.KindResolverDeps{
		Manager: rt.mgr, Libraries: a.libraries, Items: rt.pluginitems, Blobs: rt.blobcache, Catalog: rt.kindCatalog,
		Indexer: oneNZB{nzb: posted.NZB}, Resolver: a.resolver, Engine: engine, Logger: log,
	})

	in, err := a.kindSourceFunc()(ctx, &core.Viewer{ID: 1, IsOwner: true}, item.Key)
	if err != nil {
		t.Fatal(err)
	}
	opened, release, err := in.OpenCandidate(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if _, ok := opened.(core.PreviewSource); !ok {
		t.Fatalf("%T gives no previews", opened)
	}
	// Some plays have the source once more in a wrapper of their own.
	src, ok := wrapKindMediaSource(&frontend.KindMedia{ReaderAt: opened, Closer: opened, Size: opened.Size(), Name: opened.Name(), MediaSource: opened}, "kind:other").(interface {
		core.PreviewSource
		core.HeldReaderAt
		core.MetadataReaderAt
	})
	if !ok || src.PreviewService() != "usenet" {
		t.Fatalf("%T gives no previews", src)
	}
	if err := disk.Pin(release.ID, "playback:live"); err != nil {
		t.Fatal(err)
	}
	if _, err := src.ReadMetadataAtContext(ctx, make([]byte, 4*part), 0); err != nil {
		t.Fatal(err)
	}
	// Pieces are written after the read, and the first one makes the folder of the release.
	waitUntil(t, "what was played to be on the disk", func() bool { return src.HeldFrom(0, 4*part) == 4*part })
	// One article is there, and the next one is missing.
	news.Remove(posted.Files[0].Segments[21].MessageID)
	cost, err := src.FillPreview(ctx, 20*part, 2*part)
	if !errors.Is(err, errors.ErrUnsupported) || cost.Requests != 2 {
		t.Fatalf("%+v, %v", cost, err)
	}
	got := make([]byte, part)
	if _, err := src.ReadHeldAtContext(ctx, got, 20*part); err != nil || !bytes.Equal(got, film[20*part:][:part]) {
		t.Errorf("the piece is not here: %v", err)
	}
	if !src.PreviewReserve(20*part, 21*part) || src.PreviewReserve(20*part, 22*part) {
		t.Error("the reserve does not follow what is here")
	}
	again, _, err := in.OpenCandidate(ctx, nil)
	if err != nil {
		t.Fatalf("the release is blamed: %v", err)
	}
	again.Close()
}

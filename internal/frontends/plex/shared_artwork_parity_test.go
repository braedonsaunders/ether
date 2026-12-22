package plex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/overlays"
)

func TestSharedArtworkDiscoveryIdentityAndBytesMatchPlex(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	ctx := context.Background()
	ov := overlays.New(discoveryDB(t), overlays.Options{Images: &discoveryImageSource{}})
	if err := ov.SaveSettings(ctx, overlays.Settings{Enabled: true, Localize: true}); err != nil {
		t.Fatal(err)
	}
	d := &discovery.Features{Overlays: ov, Localize: func(_ context.Context, title *core.Title, lang string) (*core.Title, error) {
		cp := *title
		cp.PosterPath = "/" + lang + "-poster.jpg"
		return &cp, nil
	}}
	f.srv.setDiscovery(d.Frontend())
	req := frontend.ArtworkRequest{Viewer: &ownerUser, Item: fightClub.Key, Device: core.Device{Language: "fr"}}
	source := (FrontendArtwork{Server: f.srv}).source()
	pageSource, ok := source.(interface {
		ListPage(context.Context, *core.Viewer, core.Device, []core.Title) (map[core.RatingKey][]frontend.Image, error)
	})
	if !ok {
		t.Fatal("missing shared page artwork source")
	}
	page, err := pageSource.ListPage(ctx, req.Viewer, req.Device, []core.Title{fightClub})
	if err != nil {
		t.Fatal(err)
	}
	if images, ready := page[fightClub.Key]; ready {
		t.Fatalf("pending artwork reached the page signer: %+v", images)
	}
	pr := &Request{User: &ownerUser, Language: "fr"}
	if md := f.srv.metadata(ctx, pr, &fightClub, renderOpts{}); md.Thumb != "" || md.Art != "" || len(md.Image) != 0 {
		t.Fatalf("pending artwork advertised fallback images: %+v", md)
	}
	startDiscoveryWorker(t, d)
	awaitDiscoveryArtwork(t, d, &fightClub, "fr")
	page, err = pageSource.ListPage(ctx, req.Viewer, req.Device, []core.Title{fightClub})
	if err != nil {
		t.Fatal(err)
	}
	images := page[fightClub.Key]
	md := f.srv.metadata(ctx, pr, &fightClub, renderOpts{})
	selected := f.srv.discovery().SelectArtwork(ctx, &ownerUser, &fightClub, "fr")
	legacyIdentity := fmt.Sprintf("/library/metadata/%s/discoveryPoster/%s?lang=fr", fightClub.Key.String(), selected.PosterVersion)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%d\x00%s\x00%s\x00%s\x00%s", ownerUser.ID, fightClub.Key, "fr", frontend.ImagePoster, legacyIdentity, "artwork-v1")))
	expected := base64.RawURLEncoding.EncodeToString(sum[:])
	var poster frontend.Image
	for _, image := range images {
		if image.Kind == frontend.ImagePoster {
			poster = image
			break
		}
	}
	if poster.Path != expected || poster.Tag != expected {
		t.Fatalf("opaque identity changed: %+v want %s", poster, expected)
	}
	got, ct, err := source.Read(ctx, req, poster, frontend.ArtworkTransform{Width: 300})
	if err != nil {
		t.Fatal(err)
	}
	direct := f.get(t, md.Thumb+"?width=300")
	if direct.Code != 200 || ct != direct.Header().Get("Content-Type") || !bytes.Equal(got, direct.Body.Bytes()) {
		t.Fatalf("shared discovery differs: %q %s versus %q %d", got, ct, direct.Body.Bytes(), direct.Code)
	}
}

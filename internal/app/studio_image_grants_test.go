package app

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/discovery"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"github.com/braedonsaunders/ether/internal/store"
)

type studioGrantImage []byte

func (data studioGrantImage) Get(context.Context, string, int) ([]byte, string, error) {
	return data, "image/jpeg", nil
}

type deniedStudioArtwork struct{ frontend.Artwork }

func (deniedStudioArtwork) Read(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
	return nil, "", core.ErrUnauthorized
}

func TestStudioPageGrantAndMetadataSurviveTitleHydration(t *testing.T) {
	ctx := t.Context()
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppOwner(t)
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	if err := jpeg.Encode(&input, image.NewRGBA(image.Rect(0, 0, 48, 72)), nil); err != nil {
		t.Fatal(err)
	}
	// Leave CreditsPage unset on the renderer to exercise the title-keyword
	// fallback as well as the normal projected rows used to sign the grant.
	studio := overlays.New(a.db, overlays.Options{Images: studioGrantImage(input.Bytes())})
	t.Cleanup(studio.Close)
	source := *a.artwork
	source.Discovery = (&discovery.Features{Overlays: studio}).Frontend()
	work, cancel := context.WithCancel(ctx)
	q := artworkservice.NewMetadataQueue(work, a.db, a.users.ActiveUser, source.Read)
	t.Cleanup(func() {
		cancel()
		q.Wait()
	})
	exp, err := a.newSurfaceExperience("vela", &source)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "studio-grant-hydration"}
	credential, err := grants.Issue(ctx, owner.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	newSigner := func(source frontend.Artwork) *identity.ImageGrantService {
		t.Helper()
		signer, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
		if err != nil {
			t.Fatal(err)
		}
		signer.SetImageKey([]byte("studio-test-grant"))
		return signer
	}
	signer, denied := newSigner(&source), newSigner(deniedStudioArtwork{&source})
	for i, tc := range []struct {
		name   string
		canvas *overlays.CanvasDesign
		layers *overlays.DesignLayers
		facts  core.TitleFacts
	}{
		{name: "portrait ignores genre", canvas: &overlays.CanvasDesign{}},
		{name: "credits and landscape details", canvas: &overlays.CanvasDesign{
			LandscapeLook: &landscapelook.Settings{}, Objects: map[string]overlays.ObjectPlacement{"credits": {}},
		}, facts: core.FactGenres | core.FactKeywords},
		{name: "portrait info line renders selected genre", layers: &overlays.DesignLayers{
			Info: &overlays.InfoLine{Kind: "clean", Fields: []string{"genre", "year"}, X: .5, Y: .8, Size: .06, Color: "#ffffff"},
		}, facts: core.FactGenres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := overlays.Settings{Enabled: true, Details: true, Canvas: tc.canvas, Layers: tc.layers}
			if err := a.overlays.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}
			if err := studio.SaveSettings(ctx, settings); err != nil {
				t.Fatal(err)
			}
			if facts := studio.ArtworkRowFacts(ctx); facts != tc.facts {
				t.Fatalf("artwork facts = %v, want %v", facts, tc.facts)
			}
			key := core.MovieKey(int64(1000 + i))
			for _, statement := range []string{
				`INSERT INTO catalog_titles(key,type,title,poster,year,browsable,released_ts) VALUES(?,'movie','Grant fixture','/grant.jpg',2001,1,978307200)`,
				`INSERT INTO catalog_genres(key,genre) VALUES(?,'Drama')`,
				`INSERT INTO catalog_keywords(key,keyword) VALUES(?,'AfterCreditsStinger')`,
			} {
				if _, err := a.db.ExecContext(ctx, statement, key); err != nil {
					t.Fatal(err)
				}
			}

			rowCtx := frontend.WithArtworkKinds(frontend.WithArtworkRows(core.WithCatalogViewer(ctx, owner)), map[string]bool{frontend.ImagePoster: true})
			// Simulate an earlier page projection with no rendering facts.
			if _, err := a.catalog.ArtworkRows(rowCtx, []core.RatingKey{key}, 0); err != nil {
				t.Fatal(err)
			}
			projected, err := a.studioArtworkRows(rowCtx, []core.RatingKey{key}, 0)
			if err != nil {
				t.Fatal(err)
			}
			cold := projected[key]
			if cold.Key != key || (tc.facts&core.FactGenres != 0) != (len(cold.Genres) == 1) ||
				(tc.facts&core.FactKeywords != 0) != (len(cold.Keywords) == 1) {
				t.Fatalf("cold artwork facts: genres=%v keywords=%v", cold.Genres, cold.Keywords)
			}
			listed, err := exp.(frontend.ItemArtworkPage).ItemArtworkPage(rowCtx, owner, device, []core.RatingKey{key})
			if err != nil || len(listed[key]) != 1 {
				t.Fatalf("cold artwork page = %+v, error = %v", listed, err)
			}
			page, err := signer.SignPage(ctx, frontend.ImagePageRequest{Credential: credential, Device: device, Titles: []core.Title{{Key: key}}})
			if err != nil || len(page) != 1 || len(page[0].Images) != 1 || page[0].Images[0].Secret == "" {
				t.Fatalf("sign cold page: %+v, %v", page, err)
			}

			stored, err := a.catalog.StoredTitle(ctx, key)
			if err != nil || len(stored.Genres) != 1 || len(stored.Keywords) != 1 {
				t.Fatalf("hydrate title: %+v, %v", stored, err)
			}
			if coldVersion, storedVersion := studio.Version(ctx, owner, &cold, ""), studio.Version(ctx, owner, stored, ""); coldVersion != storedVersion {
				t.Fatalf("poster version changed on hydration: %q → %q", coldVersion, storedVersion)
			}
			req := frontend.ArtworkRequest{Viewer: owner, Item: key, Device: device}
			img := listed[key][0]
			q.Observe(ctx, req, img)
			wait, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			if err := q.WaitIdle(wait); err != nil {
				t.Fatal(err)
			}
			if metadata := q.Get(ctx, req, img); metadata.BlurHash == "" || metadata.ThumbHash == "" {
				t.Fatal("metadata worker could not hash the cold poster descriptor")
			}

			secret := page[0].Images[0].Secret
			get := httptest.NewRequest(http.MethodGet, "/image", nil)
			ok := httptest.NewRecorder()
			signer.Serve(ok, get, secret)
			if _, err := jpeg.Decode(ok.Body); ok.Code != http.StatusOK || err != nil {
				t.Fatalf("serve hydrated poster: status=%d, image=%v", ok.Code, err)
			}
			hidden := httptest.NewRecorder()
			denied.Serve(hidden, get, secret)
			if hidden.Code != http.StatusNotFound {
				t.Fatalf("withdrawn Vela artwork status = %d, want 404", hidden.Code)
			}
		})
	}
}

func TestPageGrantWaitsForLocalizedArtwork(t *testing.T) {
	ctx := t.Context()
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppOwner(t)
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(1234)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,title,poster,browsable,released_ts)
		VALUES(?,'movie','Grant fixture','/server-poster.jpg',1,978307200)`, key); err != nil {
		t.Fatal(err)
	}
	if err := a.overlays.SaveSettings(ctx, overlays.Settings{Enabled: true, Localize: true}); err != nil {
		t.Fatal(err)
	}
	features := &discovery.Features{Overlays: a.overlays, Localize: func(_ context.Context, title *core.Title, _ string) (*core.Title, error) {
		localized := *title
		localized.PosterPath = "/fr-poster.jpg"
		return &localized, nil
	}}
	source := *a.artwork
	source.Discovery = features.Frontend()
	exp, err := a.newSurfaceExperience("vela", &source)
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "localized-grant", Language: "fr"}
	credential, err := grants.Issue(ctx, owner.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, &source, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	signer.SetImageKey([]byte("localized-page-test"))
	sign := func() []frontend.ImageBatchItem {
		t.Helper()
		page, err := signer.SignPage(ctx, frontend.ImagePageRequest{Credential: credential, Device: device, Titles: []core.Title{{Key: key}}})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	if pending := sign(); len(pending) != 0 {
		t.Fatalf("queued localization issued a fallback grant: %+v", pending)
	}
	work, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		features.Run(work)
	}()
	t.Cleanup(func() { cancel(); <-done })
	var page []frontend.ImageBatchItem
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		page = sign()
		if len(page) != 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(page) != 1 || len(page[0].Images) != 1 || page[0].Images[0].Secret == "" {
		t.Fatalf("localized artwork never received a grant: %+v", page)
	}
	reopened := sign()
	if len(reopened) != 1 || len(reopened[0].Images) != 1 ||
		reopened[0].Images[0].Secret != page[0].Images[0].Secret {
		t.Fatalf("localized grant changed on reopen: %+v", reopened)
	}
}

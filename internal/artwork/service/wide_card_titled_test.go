package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type titledBackdropCatalog struct {
	storedArtwork
	titled map[core.RatingKey][2]string
}

func (c titledBackdropCatalog) TitledBackdrop(_ context.Context, key core.RatingKey) (string, string) {
	if pair, ok := c.titled[key]; ok {
		return pair[0], pair[1]
	}
	return "", ""
}

type stubUntrustedURLImages struct {
	byURL map[string][]byte
	calls []string
}

func (s *stubUntrustedURLImages) GetUntrustedURL(_ context.Context, rawURL string) ([]byte, string, error) {
	s.calls = append(s.calls, rawURL)
	if data, ok := s.byURL[rawURL]; ok {
		return data, "image/png", nil
	}
	return nil, "", core.ErrNotFound
}

func TestReadWideCardTier1PrefersTitledBackdropInViewerLanguage(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(711)
	cleanPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 30, G: 80, B: 140, A: 255})
	titledEnPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 220, G: 180, B: 40, A: 255})
	logoPNG := encodeSolidPNG(t, 120, 40, color.NRGBA{R: 240, G: 40, B: 200, A: 255})

	catalog := storedArtwork{
		key: {
			Key:          key,
			Type:         core.TypeMovie,
			Title:        "Arrival",
			BackdropPath: "/clean.png",
			LogoPath:     "/logo.png",
			Released:     time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	var fetched []string
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		fetched = append(fetched, r.URL.Path)
		body := cleanPNG
		switch {
		case strings.HasSuffix(r.URL.Path, "/titled-en.png"):
			body = titledEnPNG
		case strings.HasSuffix(r.URL.Path, "/logo.png"):
			body = logoPNG
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
		CachedVariants: func(*core.Title, string) (*tmdb.Images, bool) {
			return &tmdb.Images{
				Backdrops: []core.ArtworkImageFile{
					{FilePath: "/clean.png", Width: 1920, Height: 1080, ISO639: "", VoteAvg: 9.0},
					{FilePath: "/titled-en.png", Width: 1920, Height: 1080, ISO639: "en", VoteAvg: 6.0},
				},
			}, true
		},
	}

	// Viewer in English gets Tier 1 titled backdrop directly without calling Overlays.WideCard.
	enReq := frontend.ArtworkRequest{Viewer: viewer, Item: key, Device: core.Device{Language: "en-US"}}
	listed, _, err := source.List(ctx, enReq)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}
	data, ct, err := source.Read(ctx, enReq, frontend.WideCardArtwork(backdrop), frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" {
		t.Fatalf("Tier 1 en-US read: ct=%q err=%v", ct, err)
	}
	if !bytes.Equal(data, titledEnPNG) {
		t.Fatal("expected exact Tier 1 titled backdrop bytes")
	}
	if spy.wideCardCalls != 0 {
		t.Fatalf("Overlays.WideCard called %d times on Tier 1 hit, want 0", spy.wideCardCalls)
	}

	// Viewer in French has no French titled backdrop -> falls back to Tier 2 composite.
	frReq := frontend.ArtworkRequest{Viewer: viewer, Item: key, Device: core.Device{Language: "fr-CA"}}
	frListed, _, err := source.List(ctx, frReq)
	if err != nil {
		t.Fatal(err)
	}
	var frBackdrop frontend.Image
	for _, img := range frListed {
		if img.Kind == frontend.ImageBackdrop {
			frBackdrop = img
			break
		}
	}
	data, ct, err = source.Read(ctx, frReq, frontend.WideCardArtwork(frBackdrop), frontend.ArtworkTransform{})
	if err != nil || ct != "image/jpeg" {
		t.Fatalf("Tier 2 fr-CA fallback read: ct=%q err=%v", ct, err)
	}
	if spy.wideCardCalls != 1 {
		t.Fatalf("Overlays.WideCard called %d times on non-matching language, want 1", spy.wideCardCalls)
	}
	if got, _, err := image.Decode(bytes.NewReader(data)); err != nil || got.Bounds() != image.Rect(0, 0, 960, 540) {
		t.Fatalf("Tier 2 fallback bounds=%v err=%v", got, err)
	}
}

func TestReadWideCardTier1UsesConnectedProviderLandscapeThumb(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(712)
	cleanPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 30, G: 80, B: 140, A: 255})
	fanartThumbPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 90, G: 210, B: 120, A: 255})
	fanartURL := "https://assets.fanart.tv/fanart/movies/712/moviethumb/en.png"

	catalog := storedArtwork{
		key: {
			Key:          key,
			Type:         core.TypeMovie,
			Title:        "Dune",
			BackdropPath: "/clean.png",
			LogoPath:     "/logo.png",
			Released:     time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	urlImages := &stubUntrustedURLImages{byURL: map[string][]byte{fanartURL: fanartThumbPNG}}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(cleanPNG)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
		URLImages:  urlImages,
		CachedVariants: func(*core.Title, string) (*tmdb.Images, bool) {
			return &tmdb.Images{
				Backdrops: []core.ArtworkImageFile{
					{FilePath: "/clean.png", Width: 1920, Height: 1080, ISO639: ""},
				},
				Thumbs: []core.ArtworkImageFile{
					{FilePath: fanartURL, Width: 1000, Height: 562, ISO639: "en", VoteAvg: 5},
				},
			}, true
		},
	}

	req := frontend.ArtworkRequest{Viewer: viewer, Item: key, Device: core.Device{Language: "en-US"}}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}
	data, ct, err := source.Read(ctx, req, frontend.WideCardArtwork(backdrop), frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" {
		t.Fatalf("fanart thumb read: ct=%q err=%v", ct, err)
	}
	if !bytes.Equal(data, fanartThumbPNG) {
		t.Fatal("expected exact fanart.tv landscape thumb bytes")
	}
	if spy.wideCardCalls != 0 {
		t.Fatalf("Overlays.WideCard called %d times on provider thumb hit, want 0", spy.wideCardCalls)
	}
	if len(urlImages.calls) != 1 || urlImages.calls[0] != fanartURL {
		t.Fatalf("URLImages calls = %v, want [%s]", urlImages.calls, fanartURL)
	}
}

func TestReadWideCardTier1UsesPersistedCatalogTitledBackdropAndDefaultLanguage(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(713)
	cleanPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 30, G: 80, B: 140, A: 255})
	persistedPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 250, G: 120, B: 60, A: 255})

	catalog := titledBackdropCatalog{
		storedArtwork: storedArtwork{
			key: {
				Key:          key,
				Type:         core.TypeMovie,
				Title:        "Interstellar",
				BackdropPath: "/clean.png",
				Released:     time.Unix(1, 0),
			},
		},
		titled: map[core.RatingKey][2]string{
			key: {"/persisted-en.png", "en"},
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		body := cleanPNG
		if strings.HasSuffix(r.URL.Path, "/persisted-en.png") {
			body = persistedPNG
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:         catalog,
		LandscapeThumb:  true, // mimics MediaBrowser public tags clearing req.Device.Language
		DefaultLanguage: func() string { return "en-US" },
		Visibility:      experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:       &frontend.DiscoveryFeatures{Overlays: spy},
		Images:          images,
		ImageURL:        func(path, size string) string { return "https://fixture.invalid/" + size + path },
	}

	req := frontend.ArtworkRequest{Viewer: viewer, Item: key}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}
	data, ct, err := source.Read(ctx, req, frontend.WideCardArtwork(backdrop), frontend.ArtworkTransform{})
	if err != nil || ct != "image/png" {
		t.Fatalf("persisted titled backdrop read: ct=%q err=%v", ct, err)
	}
	if !bytes.Equal(data, persistedPNG) {
		t.Fatal("expected persisted catalog titled backdrop bytes")
	}
	if spy.wideCardCalls != 0 {
		t.Fatalf("Overlays.WideCard called %d times on persisted hit, want 0", spy.wideCardCalls)
	}
}

func TestReadWideCardRespectsManualBackdropAndAuthorization(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(714)
	cleanPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 30, G: 80, B: 140, A: 255})
	titledPNG := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 250, G: 210, B: 40, A: 255})

	catalog := storedArtwork{
		key: {
			Key:                    key,
			Type:                   core.TypeMovie,
			Title:                  "Custom Art Movie",
			BackdropPath:           "/clean.png",
			TitledBackdropPath:     "/titled-en.png",
			TitledBackdropLanguage: "en",
			ManualArtwork:          core.ManualBackdrop,
			Released:               time.Unix(1, 0),
		},
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	var fetchedTitled bool
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(r *http.Request) (*http.Response, error) {
		body := cleanPNG
		if strings.HasSuffix(r.URL.Path, "/titled-en.png") {
			fetchedTitled = true
			body = titledPNG
		}
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	})})

	spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
	source := Source{
		Catalog:    catalog,
		Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
		Discovery:  &frontend.DiscoveryFeatures{Overlays: spy},
		Images:     images,
		ImageURL:   func(path, size string) string { return "https://fixture.invalid/" + size + path },
	}

	req := frontend.ArtworkRequest{Viewer: viewer, Item: key, Device: core.Device{Language: "en-US"}}
	listed, _, err := source.List(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var backdrop frontend.Image
	for _, img := range listed {
		if img.Kind == frontend.ImageBackdrop {
			backdrop = img
			break
		}
	}

	// Forged/unauthorized image reference must fail before any remote titled fetch.
	forged := frontend.Image{Kind: frontend.ImageBackdrop, Path: "forged-ref", Tag: "forged-ref"}
	if _, _, err := source.Read(ctx, req, frontend.WideCardArtwork(forged), frontend.ArtworkTransform{}); !errors.Is(err, core.ErrUnauthorized) {
		t.Fatalf("forged widecard err = %v, want ErrUnauthorized", err)
	}
	if fetchedTitled {
		t.Fatal("unauthorized request fetched remote titled backdrop")
	}

	// ManualBackdrop skips Tier 1 remote titled backdrop and composites in Tier 2/3.
	data, ct, err := source.Read(ctx, req, frontend.WideCardArtwork(backdrop), frontend.ArtworkTransform{})
	if err != nil || ct != "image/jpeg" || len(data) == 0 {
		t.Fatalf("manual backdrop widecard read: ct=%q len=%d err=%v", ct, len(data), err)
	}
	if fetchedTitled {
		t.Fatal("manual backdrop unexpectedly fetched Tier 1 titled backdrop")
	}
	if spy.wideCardCalls != 1 {
		t.Fatalf("Overlays.WideCard called %d times for manual backdrop, want 1", spy.wideCardCalls)
	}
}

type studioWideOverlays struct {
	*spyDiscoveryOverlays
	card []byte
}

func (s studioWideOverlays) HasWideCard(context.Context, *core.Title) bool { return true }

func (s studioWideOverlays) LandscapeCard(context.Context, *core.User, *core.Title, string, int) ([]byte, string, error) {
	if s.card == nil {
		return nil, "", core.ErrNotAvailable
	}
	return s.card, "image/jpeg", nil
}

// The owner's own design for wide cards is what rows of them get. A big picture
// on top asks without the design's version and gets the plain card, as does a
// design that cannot be drawn, which nothing may keep.
func TestReadWideCardUsesTheStudioDesign(t *testing.T) {
	ctx := context.Background()
	key := core.MovieKey(713)
	clean := encodeSolidPNG(t, 160, 90, color.NRGBA{R: 30, G: 80, B: 140, A: 255})
	catalog := storedArtwork{key: {Key: key, Type: core.TypeMovie, Title: "Arrival", BackdropPath: "/clean.png", Released: time.Unix(1, 0)}}
	viewer := &core.User{ID: 7, IsOwner: true}
	images := newFixtureRemoteCache(1<<20, &http.Client{Transport: imageTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"image/png"}}, Body: io.NopCloser(bytes.NewReader(clean))}, nil
	})})
	for name, tc := range map[string]struct {
		card []byte
		hero bool
	}{"drawn": {card: []byte("studio card")}, "failed": {}, "hero": {card: []byte("studio card"), hero: true}} {
		card := tc.card
		spy := &spyDiscoveryOverlays{delegate: overlays.New(nil, overlays.Options{CacheDir: t.TempDir()})}
		source := Source{
			Catalog:    catalog,
			Visibility: experience.Visibility{Policy: &artworkPolicy{viewer: viewer}},
			Discovery: &frontend.DiscoveryFeatures{
				Overlays: studioWideOverlays{spy, card},
				SelectArtworkFn: func(_ context.Context, _ *core.User, t *core.Title, _ string) frontend.DiscoveryArtworkSelection {
					return frontend.DiscoveryArtworkSelection{Title: t, WideCardVersion: "a1"}
				},
			},
			Images:   images,
			ImageURL: func(path, size string) string { return "https://fixture.invalid/" + size + path },
		}
		req := frontend.ArtworkRequest{Viewer: viewer, Item: key, Device: core.Device{Language: "en-US"}}
		listed, _, err := source.List(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(listed, func(img frontend.Image) bool { return img.Kind == frontend.ImageBackdrop })
		if i < 0 {
			t.Fatal("no backdrop listed")
		}
		if tc.hero {
			listed[i].WideVersion = ""
		}
		read := kitimages.TrackCachePolicy(ctx)
		data, _, err := source.Read(read, req, frontend.WideCardArtwork(listed[i]), frontend.ArtworkTransform{})
		if err != nil {
			t.Fatal(name, err)
		}
		plain := card == nil || tc.hero
		if !plain && !bytes.Equal(data, card) || plain && spy.wideCardCalls != 1 {
			t.Fatalf("%s: got %d bytes, plain cards %d", name, len(data), spy.wideCardCalls)
		}
		if kitimages.NoStore(read) != (card == nil) {
			t.Fatalf("%s: must not be kept = %v", name, kitimages.NoStore(read))
		}
	}
}

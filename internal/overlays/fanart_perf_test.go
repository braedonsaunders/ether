package overlays

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestResolveArtworkSkipsFallbackLogoOnPageListing(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var fallbackCalls atomic.Int32
	s := New(db, Options{
		FallbackLogo: func(context.Context, *core.Title, string) string {
			fallbackCalls.Add(1)
			return "https://assets.fanart.tv/fanart/movies/603/hdmovielogo/test.png"
		},
	})
	if err := s.SaveSettings(ctx, Settings{
		Enabled:     true,
		ArtworkMode: ArtworkModeTextless,
	}); err != nil {
		t.Fatal(err)
	}

	title := &core.Title{
		Key:          core.MovieKey(603),
		Type:         core.TypeMovie,
		Title:        "The Matrix",
		PosterPath:   "/poster.jpg",
		BackdropPath: "/backdrop.jpg",
		LogoPath:     "",
	}

	_, _, _ = s.PathsWithBackdropPin(ctx, nil, title, "en-US")
	_, _ = s.VersionWithReleaseLabel(ctx, nil, title, "en-US")

	if got := fallbackCalls.Load(); got != 0 {
		t.Fatalf("FallbackLogo called %d times on page listing, want 0", got)
	}
}

func TestResolveArtworkShortCircuitsFallbackLogoWhenTitleTextEnabled(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var fallbackCalls atomic.Int32
	var variantCalls atomic.Int32
	var seenTarget string
	s := New(db, Options{
		FallbackLogo: func(context.Context, *core.Title, string) string {
			fallbackCalls.Add(1)
			return "https://assets.fanart.tv/fanart/movies/603/hdmovielogo/test.png"
		},
		Variants: func(ctx context.Context, _ *core.Title, _ string) (Artwork, error) {
			variantCalls.Add(1)
			seenTarget = RenderVariantTarget(ctx)
			return Artwork{
				Posters: []Variant{{Path: "/textless-poster.jpg", Language: ""}},
			}, nil
		},
	})

	style := defaultTitleTextStyle()
	cfg := normalizeSettings(Settings{
		Enabled:     true,
		ArtworkMode: ArtworkModeTextless,
		Layers:      &DesignLayers{TitleText: &style},
	})
	title := &core.Title{
		Key:          core.MovieKey(603),
		Type:         core.TypeMovie,
		Title:        "The Matrix",
		PosterPath:   "/poster.jpg",
		BackdropPath: "/backdrop.jpg",
		LogoPath:     "",
	}

	art := s.resolveArtwork(ctx, nil, title, cfg, "en-US", true, artworkTargetPoster)
	if got := fallbackCalls.Load(); got != 0 {
		t.Fatalf("FallbackLogo called %d times with TitleText enabled, want 0", got)
	}
	if got := variantCalls.Load(); got != 1 {
		t.Fatalf("Variants called %d times, want 1", got)
	}
	if seenTarget != "poster" {
		t.Fatalf("RenderVariantTarget(ctx) = %q, want %q", seenTarget, "poster")
	}
	if !art.PosterTextless || art.Poster != "/textless-poster.jpg" {
		t.Fatalf("got poster=%q textless=%v, want /textless-poster.jpg textless=true", art.Poster, art.PosterTextless)
	}
}

func TestProviderVariantsSetsRenderVariantTarget(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var seenTarget string
	s := New(db, Options{
		Variants: func(ctx context.Context, _ *core.Title, _ string) (Artwork, error) {
			seenTarget = RenderVariantTarget(ctx)
			return Artwork{
				Backdrops: []Variant{{Path: "/textless-backdrop.jpg", Language: ""}},
			}, nil
		},
	})

	cfg := normalizeSettings(Settings{
		Enabled:     true,
		ArtworkMode: ArtworkModeTextless,
	})
	title := &core.Title{
		Key:          core.MovieKey(603),
		Type:         core.TypeMovie,
		Title:        "The Matrix",
		PosterPath:   "/poster.jpg",
		BackdropPath: "/backdrop.jpg",
		LogoPath:     "/logo.png",
	}

	art := s.resolveArtwork(ctx, nil, title, cfg, "en-US", true, artworkTargetLandscape)
	if seenTarget != "backdrop" {
		t.Fatalf("RenderVariantTarget(ctx) = %q, want %q", seenTarget, "backdrop")
	}
	if !art.BackdropTextless || art.Backdrop != "/textless-backdrop.jpg" {
		t.Fatalf("got backdrop=%q textless=%v, want /textless-backdrop.jpg textless=true", art.Backdrop, art.BackdropTextless)
	}
}

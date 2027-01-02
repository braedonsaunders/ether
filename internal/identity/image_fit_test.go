package identity

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestGrantedLogoFitsWithArtworkVault(t *testing.T) {
	// Use the source geometry seen on Roku and the same cache as a running server.
	var pixels bytes.Buffer
	if err := png.Encode(&pixels, image.NewGray(image.Rect(0, 0, 3222, 1294))); err != nil {
		t.Fatal(err)
	}
	cache := artwork.NewImages(artwork.ImagesOptions{Database: store.OpenTest(t), Node: "test", PackDir: t.TempDir()})
	defer cache.Close()
	src := artworkservice.Source{
		Images: artworkservice.NewBackedRemoteCache(cache),
		PluginImage: func(context.Context, *core.Viewer, string, string) (string, error) {
			return "logo", nil
		},
		PluginItemArtwork: func(context.Context, string, string) ([]byte, string, error) {
			return pixels.Bytes(), "image/png", nil
		},
	}
	img := frontend.Image{Kind: frontend.ImageLogo, Path: frontend.PluginImagePrefix + "logo"}
	for _, tc := range []struct {
		surface       frontend.Protocol
		query         string
		width, height int
	}{
		{"jellyfin", "maxWidth=300&maxHeight=65&quality=90&format=Png", 161, 65},
		{"jellyfin", "maxwidth=300&maxheight=65&quality=90&format=Png", 161, 65},
		{"emby", "MAXWIDTH=300&FiLlHeIgHt=65", 161, 65},
		{"emby", "width=140&maxWidth=300&fillWidth=200&w=500", 140, 56},
		{"jellyfin", "height=65&maxHeight=90&fillHeight=100&h=200", 161, 65},
		{"jellyfin", "MaxWidth=200&FillWidth=140", 140, 56},
		{"jellyfin", "width=4000&height=4000", 3222, 1294},
		{"vela", "w=300&h=65", 161, 65},
	} {
		s := ImageGrantService{surface: tc.surface, artwork: src}
		w := httptest.NewRecorder()
		s.writeGrantedImage(w, httptest.NewRequest("GET", "/?"+tc.query, nil), nil, core.Device{}, 0, "", img)
		cfg, err := png.DecodeConfig(w.Body)
		if w.Code != 200 || err != nil || cfg.Width != tc.width || cfg.Height != tc.height {
			t.Errorf("%s %s: status %d, got %dx%d (%v), want %dx%d", tc.surface, tc.query, w.Code, cfg.Width, cfg.Height, err, tc.width, tc.height)
		}
	}
}

type velaImagePixels []byte

func (p velaImagePixels) Get(context.Context, string, int) ([]byte, string, error) {
	return p, "image/jpeg", nil
}

type failedVelaArtwork struct {
	frontendtest.Artwork
	err error
}

func (a failedVelaArtwork) Read(context.Context, frontend.ArtworkRequest, frontend.Image, frontend.ArtworkTransform) ([]byte, string, error) {
	return nil, "", a.err
}

func TestVelaOptionalImageUnavailable(t *testing.T) {
	logo, ok := frontend.PluginImage("sports", "https://a.espncdn.com/team.svg")
	if !ok {
		t.Fatal("invalid logo fixture")
	}
	avatar, ok := frontend.ViewerAvatarImage(&core.Viewer{ID: 1, PlexID: 2, Thumb: "https://plex.tv/avatar.png"})
	if !ok {
		t.Fatal("invalid avatar fixture")
	}
	for _, tc := range []struct {
		image frontend.Image
		err   error
	}{
		{logo, artwork.ErrNotFound},
		{logo, artwork.ErrSVG},
		{logo, context.DeadlineExceeded},
		{avatar, frontend.ErrPlexUnreachable},
	} {
		service := &ImageGrantService{surface: "vela", artwork: failedVelaArtwork{err: tc.err}}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/vela/v0/images/opaque?w=96", nil)
		service.writeGrantedImage(w, req, &core.Viewer{ID: 1}, core.Device{}, 0, "", tc.image)
		if w.Code != http.StatusNotFound || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s, %v: status %d, cache control %q", tc.image.Kind, tc.err, w.Code, w.Header().Get("Cache-Control"))
		}
	}
}

func TestVelaGrantedImagePixels(t *testing.T) {
	var pixels bytes.Buffer
	if err := jpeg.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 640, 360)), nil); err != nil {
		t.Fatal(err)
	}
	service := &ImageGrantService{surface: "vela", images: velaImagePixels(pixels.Bytes())}
	for _, tc := range []struct {
		query         string
		width, height int
	}{{"", 640, 360}, {"?w=0", 640, 360}, {"?w=320&h=180", 320, 180}, {"?w=200", 200, 112}, {"?h=90", 160, 90}, {"?w=1920&h=1080", 640, 360}} {
		req := httptest.NewRequest("GET", "/"+tc.query, nil)
		w := httptest.NewRecorder()
		service.writeGrantedImage(w, req, &core.Viewer{ID: 1}, core.Device{}, core.MovieKey(1), "", frontend.Image{Kind: frontend.ImageBackdrop})
		cfg, _, err := image.DecodeConfig(w.Body)
		if err != nil || w.Code != 200 || cfg.Width != tc.width || cfg.Height != tc.height {
			t.Fatalf("%s: status%d pixels%dx%d error%v", tc.query, w.Code, cfg.Width, cfg.Height, err)
		}
	}
}

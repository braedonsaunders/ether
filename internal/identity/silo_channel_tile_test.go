package identity_test

import (
	"bytes"
	"context"
	"image"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/store"
)

type tileChannels map[string]livetv.Channel

func (c tileChannels) PermittedChannels(_ context.Context, _ *core.User, ids []string) (map[string]livetv.Channel, error) {
	result := make(map[string]livetv.Channel, len(ids))
	for _, id := range ids {
		if channel, ok := c[id]; ok {
			result[id] = channel
		}
	}
	return result, nil
}

type tileSVGLogo struct{}

func (tileSVGLogo) GetUntrustedURL(context.Context, string) ([]byte, string, error) {
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 100"><rect width="400" height="100" fill="#c80000"/></svg>`), "image/svg+xml", nil
}

func TestSiloGrantedChannelLogoTiles(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(1,123,0,0)`); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, members{db}, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	channels := tileChannels{
		"svg":       {ID: "svg", Name: "News", Logo: "https://example.invalid/news.svg"},
		"generated": {ID: "generated", Name: "Local News", Number: "2"},
	}
	source := artworkservice.Source{LiveTV: channels, URLImages: tileSVGLogo{}, Raster: artwork.NewSVGRasterizer()}

	grant := func(surface frontend.Protocol, id, path string) func(string, string) *httptest.ResponseRecorder {
		t.Helper()
		svc, err := identity.NewArtworkImageGrantService(db, surface, grants, func() frontend.Experience {
			return frontendtest.Experience{}
		}, source, time.Hour, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		svc.SetImageKey([]byte("test-node-image-key"))
		cred, err := grants.Issue(ctx, 1, nil, string(surface), core.Device{})
		if err != nil {
			t.Fatal(err)
		}
		secret, err := svc.Issue(ctx, frontend.ImageGrantRequest{
			Credential: cred, Channel: id, Image: source.ChannelImage(&core.Viewer{ID: 1}, channels[id]),
		})
		if err != nil || secret == "" {
			t.Fatalf("issue %s channel image: %q, %v", surface, secret, err)
		}
		return func(query, validator string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, path+secret+query, nil)
			if validator != "" {
				req.Header.Set("If-None-Match", validator)
			}
			w := httptest.NewRecorder()
			svc.Serve(w, req, secret)
			return w
		}
	}
	checkRaster := func(w *httptest.ResponseRecorder, format string, width, height int) string {
		t.Helper()
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/"+format {
			t.Fatalf("image response: %d %v", w.Code, w.Header())
		}
		cfg, kind, err := image.DecodeConfig(bytes.NewReader(w.Body.Bytes()))
		if err != nil || kind != format || cfg.Width != width || cfg.Height != height {
			t.Fatalf("image = %s %dx%d, %v, want %s %dx%d", kind, cfg.Width, cfg.Height, err, format, width, height)
		}
		if tag := w.Header().Get("ETag"); tag != "" && w.Header().Get("Cache-Control") == "private, no-cache" {
			return tag
		}
		t.Fatalf("missing revalidation headers: %v", w.Header())
		return ""
	}

	silo := grant("silo", "svg", "/api/v2/images/")
	original := checkRaster(silo("", ""), "png", 500, 125)
	posterQuery := "?tile=poster&maxWidth=96&h=120"
	poster := checkRaster(silo(posterQuery, original), "png", 80, 120)
	backdropQuery := "?tile=backdrop&fillWidth=160&h=100"
	backdrop := checkRaster(silo(backdropQuery, poster), "png", 160, 90)
	if original == poster || original == backdrop || poster == backdrop {
		t.Fatalf("shared cache validator: original=%q poster=%q backdrop=%q", original, poster, backdrop)
	}
	if code := silo(posterQuery, poster).Code; code != http.StatusNotModified {
		t.Fatalf("matching poster validator: %d", code)
	}
	if code := silo("?tile=square", original).Code; code != http.StatusNotModified {
		t.Fatalf("unknown tile should use the original validator: %d", code)
	}
	checkRaster(silo("?tile=poster&h=90&format=jpeg", ""), "jpeg", 60, 90)
	generated := grant("silo", "generated", "/api/v2/images/")
	checkRaster(generated("?tile=poster&w=100", ""), "png", 100, 150)

	vela := grant("vela", "svg", "/vela/v0/images/")
	untiled := vela("", "")
	if untiled.Code != http.StatusOK || untiled.Header().Get("Content-Type") != "image/svg+xml" || untiled.Header().Get("ETag") == "" {
		t.Fatalf("original Vela logo: %d %v", untiled.Code, untiled.Header())
	}
	if code := vela("?tile=poster", untiled.Header().Get("ETag")).Code; code != http.StatusNotModified {
		t.Fatalf("Vela tile parameter should use the original validator: %d", code)
	}
	delete(channels, "svg")
	if code := silo(posterQuery, poster).Code; code != http.StatusNotFound {
		t.Fatalf("channel hidden after issue: %d", code)
	}
}

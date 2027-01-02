package app

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/artwork"
	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/safefetch"
)

// A wide card takes Fanart.tv's picture with the title on it, in the viewer's
// language only. The first draw asks Fanart.tv and waits for nothing; when the
// answer is in, the card has a new address and the new picture.
func TestWideCardTakesFanartTitledThumb(t *testing.T) {
	t.Setenv(fanart.APIKeyEnv, "")
	ctx := t.Context()
	a := setupTestAppOwner(t)
	clean, titled, untagged := color.RGBA{B: 200, A: 255}, color.RGBA{G: 220, A: 255}, color.RGBA{R: 230, A: 255}
	pictures := map[string]color.RGBA{"/clean.jpg": clean, "/titled.jpg": titled, "/untagged.jpg": untagged}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fill, ok := pictures[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		img := image.NewRGBA(image.Rect(0, 0, 320, 180))
		draw.Draw(img, img.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
		w.Header().Set("Content-Type", "image/jpeg")
		_ = jpeg.Encode(w, img, nil)
	}))
	defer upstream.Close()

	var mu sync.Mutex
	var asked []string
	answer := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/movies/603" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		<-answer
		_, _ = fmt.Fprint(w, `{"moviethumb":[{"url":"https://assets.fanart.tv/untagged.jpg","lang":"00","likes":"99"},{"url":"https://assets.fanart.tv/titled.jpg","lang":"en","likes":"3"}]}`)
	}))
	defer api.Close()
	a.catalog.MetadataSources().Register(fanart.NewCatalogSource(func() config.Catalog {
		return config.Catalog{FanartKey: "test-personal-key"}
	}, fanart.WithBaseURL(api.URL)))
	requests := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return len(slices.DeleteFunc(slices.Clone(asked), func(p string) bool { return p != path }))
	}

	client := *upstream.Client()
	transport := client.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com"
	client.Transport = transport
	images := artwork.NewImages(artwork.ImagesOptions{HTTPClient: &client, Guard: &safefetch.Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	}})
	t.Cleanup(images.Close)
	source := *a.artwork
	source.Images = artworkservice.NewBackedRemoteCache(images)
	source.URLImages = images
	source.ImageURL = func(path, _ string) string { return "https://assets.fanart.tv" + path }

	key, refused := core.MovieKey(603), core.MovieKey(604)
	for k, tmdbID := range map[core.RatingKey]int{key: 603, refused: 604} {
		if _, err := a.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,tmdb_id,title,browsable,released_ts,backdrop)
			VALUES(?,'movie',?,'Wide fixture',1,978307200,'/clean.jpg')`, k, tmdbID); err != nil {
			t.Fatal(err)
		}
	}
	owner, err := a.users.Users(ctx)
	if err != nil || len(owner) == 0 {
		t.Fatal("no owner", err)
	}
	card := func(language string) (address string, got color.RGBA, keep bool) {
		t.Helper()
		req := frontend.ArtworkRequest{Viewer: &owner[0], Item: key, Device: core.Device{Language: language}}
		listed, _, err := source.List(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(listed, func(img frontend.Image) bool { return img.Kind == frontend.ImageBackdrop })
		if i < 0 {
			t.Fatal("no backdrop listed")
		}
		wide := frontend.WideCardArtwork(listed[i])
		read := kitimages.TrackCachePolicy(ctx)
		data, _, err := source.Read(read, req, wide, frontend.ArtworkTransform{})
		if err != nil {
			t.Fatal(err)
		}
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r, g, b, _ := img.At(img.Bounds().Dx()/2, img.Bounds().Dy()/4).RGBA()
		return wide.Path, color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 255}, !kitimages.NoStore(read)
	}
	is := func(got, want color.RGBA) bool {
		near := func(a, b uint8) bool { return max(a, b)-min(a, b) < 40 }
		return near(got.R, want.R) && near(got.G, want.G) && near(got.B, want.B)
	}

	// Fanart.tv has not answered: the card is drawn at once, and not kept.
	before, got, keep := card("en-US")
	if is(got, titled) || keep {
		t.Fatalf("card before the answer: %v, kept %v", got, keep)
	}
	for range 20 {
		card("en-US")
	}
	close(answer)
	title, err := a.catalog.StoredTitle(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "Fanart.tv's answer", func() bool { return a.wideArt.version(title) != "0" })

	after, got, keep := card("en-US")
	if !is(got, titled) || !keep {
		t.Fatalf("card after the answer: %v, kept %v", got, keep)
	}
	if after == before {
		t.Fatalf("the card kept its address %q", after)
	}
	if _, got, _ := card("fr-FR"); is(got, titled) || is(got, untagged) {
		t.Fatalf("French card took a picture in another language or without one: %v", got)
	}
	if n := requests("/movies/603"); n != 1 {
		t.Fatalf("asked %d times for one title", n)
	}

	// A refusal is remembered: further cards do not ask again.
	other, err := a.catalog.StoredTitle(ctx, refused)
	if err != nil {
		t.Fatal(err)
	}
	a.wideArt.read(ctx, other)
	waitUntil(t, "the refusal", func() bool { _, pending := a.wideArt.read(ctx, other); return !pending })
	for range 20 {
		a.wideArt.read(ctx, other)
	}
	if n := requests("/movies/604"); n != 1 {
		t.Fatalf("asked %d times after a refusal", n)
	}
}

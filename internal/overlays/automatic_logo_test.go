package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"

	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

func TestBackdropLogoPlacement(t *testing.T) {
	s := New(nil, Options{})
	art := makeTestPosterJPEG(t, 1920, 1080, color.RGBA{8, 18, 31, 255})
	e := PosterElements{Genre: "Sci-Fi", Year: 2025, NumericScore: 8.6}
	encode := func(img image.Image) []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	img := image.NewRGBA(image.Rect(0, 0, 1250, 400))
	line := func(y int, size float64, text string) {
		face, err := s.labelText(&DesignLayers{Font: "inter"}, size)
		if err != nil {
			t.Fatal(err)
		}
		face.draw(img, 0, float64(y), text, color.NRGBA{255, 139, 30, 255})
	}
	line(0, 40, "ORBIT")
	line(45, 40, "III")
	line(85, 110, "THE LAST DAWN")
	tall := encode(img)

	// Extend the glow into the details line while the solid word stays clear.
	glow := image.NewRGBA(image.Rect(0, 0, 900, 240))
	draw.Draw(glow, glow.Rect, image.NewUniform(color.NRGBA{255, 255, 255, 10}), image.Point{}, draw.Src)
	draw.Draw(glow, image.Rect(100, 60, 700, 180), image.White, image.Point{}, draw.Src)
	// Find the bottom of the orange lettering and the top of the white
	// ratings in the finished JPEG independently of the layout measurements.
	inkRows := func(t *testing.T, data []byte) (int, int) {
		t.Helper()
		out, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		bottom, top := -1, 1080
		for y := range 1080 {
			for x := range 1920 {
				r, g, b, _ := out.At(x, y).RGBA()
				if r > 180*257 && g < 170*257 && b < 80*257 {
					bottom = max(bottom, y)
				}
				if b > 150*257 && r > 150*257 {
					top = min(top, y)
				}
			}
		}
		if bottom < 0 || top == 1080 {
			t.Fatal("missing logo or ratings ink")
		}
		return bottom, top
	}
	x, y := .0427, .7244
	sideways := .16
	for _, tc := range []struct {
		name      string
		logo      []byte
		placement ObjectPlacement
	}{
		{"resized", tall, ObjectPlacement{Scale: 1.1826}},
		{"beta_1_scale_only", tall, ObjectPlacement{Scale: 1.05}},
		{"horizontal_drag", tall, ObjectPlacement{X: &sideways}},
		{"hand_placed", tall, ObjectPlacement{X: &x, Y: &y, Scale: 1.1826}},
		{"wide_logo", makeTestLogoPNG(t, 800, 120), ObjectPlacement{}},
		{"wide_glow", encode(glow), ObjectPlacement{}},
		{"scaled_glow", encode(glow), ObjectPlacement{Scale: 1.04}},
		{"no_logo", nil, ObjectPlacement{}},
		{"portrait_2x3", tall, ObjectPlacement{Scale: 1.1826}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := normalizeSettings(Settings{
				Details: true, Ratings: true, RatingLayout: RatingLayoutMinimalist, ArtworkMode: ArtworkModeTextless,
				Canvas: &CanvasDesign{LandscapeLook: &landscapelook.Settings{LogoScale: 1.3}, Objects: map[string]ObjectPlacement{"logo": tc.placement}},
			}).forLandscape()
			art := art
			if tc.name == "portrait_2x3" {
				cfg.landscapeTarget = false
				art = makeTestPosterJPEG(t, 720, 1080, color.RGBA{8, 18, 31, 255})
			}
			render := func(ctx context.Context) []byte {
				data, err := s.renderStudioPoster(ctx, art, e, nil, tc.logo, cfg, 1920)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			cp := &canvasPreview{landscape: cfg.landscapeTarget}
			render(context.WithValue(t.Context(), canvasPreviewKey{}, cp))
			var logo, details CanvasLayer
			for _, l := range cp.Layers {
				switch l.ID {
				case "logo":
					logo = l
				case "ratings":
					details = l
				}
			}
			if details.Width == 0 || (logo.Width == 0) != (tc.logo == nil) {
				t.Fatal("missing or unexpected layer")
			}
			got := render(t.Context())
			switch tc.name {
			case "resized", "horizontal_drag":
				if logo.Y+logo.Height > details.Y {
					t.Errorf("preview logo reaches %f, details start at %f", logo.Y+logo.Height, details.Y)
				}
				bottom, top := inkRows(t, got)
				if bottom >= top {
					t.Errorf("logo ends at %d, details start at %d", bottom, top)
				}
			case "beta_1_scale_only":
				// Typing 105% in the inspector saved scale without x or y.
				// The lettering still fits beside the line, so its foot stays put.
				if logo.Y >= logo.NaturalY || logo.Height <= logo.NaturalHeight {
					t.Fatal("scaled logo did not grow upwards")
				}
				delete(cfg.Canvas.Objects, "logo")
				scaled, _ := inkRows(t, got)
				original, _ := inkRows(t, render(t.Context()))
				if scaled < original-1 || scaled > original+1 {
					t.Errorf("logo foot moved from %d to %d", original, scaled)
				}
			case "hand_placed":
				if logo.X != x || logo.Y != y {
					t.Fatalf("saved placement changed to %v,%v", logo.X, logo.Y)
				}
			case "portrait_2x3":
				if cp.Width*3 != cp.Height*2 || logo.Y != logo.NaturalY {
					t.Fatal("portrait geometry changed")
				}
			case "wide_logo", "wide_glow", "scaled_glow":
				if tc.name == "wide_glow" && logo.X+logo.Width <= details.X {
					t.Fatal("glow does not reach the line")
				}
				// A line beside the word must not change a pixel of its raster,
				// even if a faint glow extends behind the lettering.
				cfg.Ratings, cfg.Details = false, false
				cfg.RatingLayout = RatingLayoutOff
				plain := &canvasPreview{landscape: true}
				render(context.WithValue(t.Context(), canvasPreviewKey{}, plain))
				if len(plain.Layers) != 1 || plain.Layers[0] != logo {
					t.Fatal("logo moved or changed with details enabled")
				}
			case "no_logo":
				cfg.ArtworkMode = ArtworkModeTextlessOnly
				if !bytes.Equal(got, render(t.Context())) {
					t.Fatal("missing logo changed the card")
				}
			}
		})
	}
}

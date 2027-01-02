package overlays

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
)

// A poster that is nearly 2:3 fills exactly that shape at every size before
// the overlays go on: the artwork keeps its proportions, the overlays are the
// ones a 2:3 poster gets, and nothing shows at the rim. Another shape stays.
func TestNearlyPosterShapeFillsTheCard(t *testing.T) {
	s := New(nil, Options{})
	encode := func(img image.Image) []byte {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	// source is grey with a red disc in the middle.
	source := func(w, h int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(img, img.Bounds(), image.NewUniform(color.Gray{Y: 128}), image.Point{}, draw.Src)
		for y := range h {
			for x := range w {
				if dx, dy := x-w/2, y-h/2; dx*dx+dy*dy < (w/4)*(w/4) {
					img.Set(x, y, color.RGBA{R: 255, A: 255})
				}
			}
		}
		return encode(img)
	}
	render := func(art []byte, cfg Settings, width int) [2]image.Image {
		legacy, err := s.renderPoster(t.Context(), art, []string{"4K"}, cfg, width, legacyRatingMarks{})
		if err != nil {
			t.Fatal(err)
		}
		studio, err := s.renderStudioPoster(t.Context(), art, PosterElements{Year: 2025}, nil, nil, cfg, width)
		if err != nil {
			t.Fatal(err)
		}
		var out [2]image.Image
		for i, data := range [][]byte{legacy, studio} {
			if out[i], err = jpeg.Decode(bytes.NewReader(data)); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	cfg := normalizeSettings(Settings{Details: true})
	for _, tc := range []struct{ w, h, width, wantW, wantH int }{
		{1000, 1426, 165, 165, 248}, {1000, 1426, 300, 300, 450}, {1000, 1426, 500, 500, 750}, {1000, 1426, 1000, 1000, 1500},
		{500, 706, 500, 500, 750}, {500, 780, 500, 500, 750},
		{500, 750, 500, 500, 750}, {600, 800, 600, 600, 800}, {500, 500, 500, 500, 500},
	} {
		for _, img := range render(source(tc.w, tc.h), cfg, tc.width) {
			b := img.Bounds()
			if b.Dx() != tc.wantW || b.Dy() != tc.wantH {
				t.Fatalf("%dx%d at %d: got %dx%d, want %dx%d", tc.w, tc.h, tc.width, b.Dx(), b.Dy(), tc.wantW, tc.wantH)
			}
		}
		// Without overlays: the disc is still round and the art reaches the rim.
		bare := render(source(tc.w, tc.h), normalizeSettings(Settings{}), tc.width)[1]
		b := bare.Bounds()
		red := func(x, y int) bool {
			r, g, _, _ := bare.At(x, y).RGBA()
			return r>>8 > 200 && g>>8 < 90
		}
		wide, tall := 0, 0
		for x := range b.Dx() {
			if red(x, b.Dy()/2) {
				wide++
			}
		}
		for y := range b.Dy() {
			if red(b.Dx()/2, y) {
				tall++
			}
		}
		if off := wide - tall; off < -2 || off > 2 {
			t.Fatalf("%dx%d at %d: the disc is %d by %d", tc.w, tc.h, tc.width, wide, tall)
		}
		for _, p := range []image.Point{{0, 0}, {b.Dx() - 1, 0}, {0, b.Dy() - 1}, {b.Dx() - 1, b.Dy() - 1}, {0, b.Dy() / 2}, {b.Dx() - 1, b.Dy() / 2}} {
			if r, _, _, _ := bare.At(p.X, p.Y).RGBA(); r>>8 < 110 || r>>8 > 145 {
				t.Fatalf("%dx%d at %d: the rim at %v is not the artwork", tc.w, tc.h, tc.width, p)
			}
		}
	}
	// Plain artwork: a nearly 2:3 poster ends up exactly like a 2:3 one, so
	// every overlay is whole.
	plain := func(w, h int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(img, img.Bounds(), image.NewUniform(color.Gray{Y: 128}), image.Point{}, draw.Src)
		return encode(img)
	}
	near, exact := render(plain(500, 713), cfg, 500), render(plain(500, 750), cfg, 500)
	for i := range near {
		if near[i].Bounds() != exact[i].Bounds() {
			t.Fatalf("bounds %v, want %v", near[i].Bounds(), exact[i].Bounds())
		}
		for y := range 750 {
			for x := range 500 {
				a, _, _, _ := near[i].At(x, y).RGBA()
				b, _, _, _ := exact[i].At(x, y).RGBA()
				if d := int(a>>8) - int(b>>8); d < -6 || d > 6 {
					t.Fatalf("overlays differ at %d,%d", x, y)
				}
			}
		}
	}
}

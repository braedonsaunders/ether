package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"testing"
)

func TestBackdropLogoAboveWrappedRatings(t *testing.T) {
	s := New(nil, Options{})
	art := makeTestPosterJPEG(t, 1920, 1080, color.RGBA{8, 18, 31, 255})
	logo := makeTestLogoPNG(t, 360, 320)
	cfg := normalizeSettings(Settings{Ratings: true, Details: true, RatingLayout: RatingLayoutMinimalist, ArtworkMode: ArtworkModeTextless, Canvas: &CanvasDesign{}}).forLandscape()
	cfg.RatingSources = []string{"imdb", "tmdb"}
	e := PosterElements{Year: 2025}
	for range 32 {
		e.RatingLabels = append(e.RatingLabels, "Critics 86/100")
	}
	cp := &canvasPreview{landscape: true}
	if _, err := s.renderStudioPoster(context.WithValue(t.Context(), canvasPreviewKey{}, cp), art, e, nil, logo, cfg, 1920); err != nil {
		t.Fatal(err)
	}
	var logoY, bottom, top float64
	for _, l := range cp.Layers {
		switch l.ID {
		case "logo":
			logoY, bottom = l.Y, l.Y+l.Height
		case "ratings":
			top = l.Y
		}
	}
	if bottom == 0 || bottom >= top {
		t.Errorf("preview logo ends at %f, ratings start at %f", bottom, top)
	}

	// Measure the gap between the white logo and the first white row on the JPEG.
	data, err := s.renderStudioPoster(t.Context(), art, e, nil, logo, cfg, 1920)
	if err != nil {
		t.Fatal(err)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	logoEnd, rowStart := -1, 1080
	for y := range 1080 {
		_, _, b, _ := img.At(960, y).RGBA()
		if y < int(top*1080) && b > 180*257 {
			logoEnd = y
		}
		for x := 60; x < 350; x++ {
			_, _, b, _ = img.At(x, y).RGBA()
			if b > 180*257 {
				rowStart = min(rowStart, y)
				break
			}
		}
	}
	if logoEnd < 0 || rowStart == 1080 || rowStart-logoEnd < 24 {
		t.Errorf("logo ends at %d, first row starts at %d", logoEnd, rowStart)
	}

	full, half, zero := 1.0, 0.5, 0.0
	for _, tc := range []struct {
		name, id  string
		placement ObjectPlacement
	}{
		{"logo_locked", "logo", ObjectPlacement{Locked: true}},
		{"ratings_locked", "ratings", ObjectPlacement{Locked: true}},
		{"logo_opacity", "logo", ObjectPlacement{Opacity: &full}},
		{"unit_scale", "ratings", ObjectPlacement{Scale: 1}},
		{"logo_half_opacity", "logo", ObjectPlacement{Opacity: &half}},
		{"logo_x", "logo", ObjectPlacement{X: &zero}},
		{"ratings_y", "ratings", ObjectPlacement{Y: &zero}},
		{"logo_scaled", "logo", ObjectPlacement{Scale: 0.8}},
		{"ratings_scaled", "ratings", ObjectPlacement{Scale: 0.8}},
		{"ratings_hidden", "ratings", ObjectPlacement{Hidden: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			design := cfg
			design.Canvas = &CanvasDesign{Objects: map[string]ObjectPlacement{tc.id: tc.placement}}
			render := func() []byte {
				result, err := s.renderStudioPoster(t.Context(), art, e, nil, logo, design, 1920)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			got := render()
			want := data
			switch tc.name {
			case "logo_half_opacity":
				// The ink changes, but its automatic position stays the same.
				design.Canvas.Objects["logo"] = ObjectPlacement{Opacity: &half, Y: &logoY}
				want = render()
			case "logo_x", "ratings_y", "logo_scaled", "ratings_scaled", "ratings_hidden":
				// Same 16:9 input with the original 42% floor.
				design.landscapeTarget = false
				want = render()
			}
			if !bytes.Equal(got, want) {
				t.Fatal("unexpected placement in finished backdrop")
			}
		})
	}
}

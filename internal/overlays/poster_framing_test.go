package overlays

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func solidPNGBytes(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type staticOverlayImages struct {
	images map[string][]byte
}

func (s staticOverlayImages) Get(_ context.Context, path string, _ int) ([]byte, string, error) {
	if b, ok := s.images[path]; ok {
		return b, "image/png", nil
	}
	return nil, "", core.ErrNotFound
}

func TestTextlessOnlyResolvesWithoutLogo(t *testing.T) {
	ctx := context.Background()
	textlessBytes := solidPNGBytes(t, 100, 150, color.NRGBA{R: 20, G: 180, B: 90, A: 255})
	origBytes := solidPNGBytes(t, 100, 150, color.NRGBA{R: 180, G: 30, B: 30, A: 255})
	images := staticOverlayImages{images: map[string][]byte{
		"/textless.png": textlessBytes,
		"/original.png": origBytes,
	}}
	svc := New(nil, Options{
		Images: images,
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{
				Posters: []Variant{
					{Path: "/original.png", Language: "en"},
					{Path: "/textless.png", Language: ""},
				},
			}, nil
		},
	})
	title := &core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "No Logo Film", PosterPath: "/original.png"}
	cfg := Settings{Enabled: true, ArtworkMode: ArtworkModeTextlessOnly}
	art := svc.resolveArtwork(ctx, nil, title, cfg, "en", true, artworkTargetPoster)
	if !art.PosterTextless || art.Poster != "/textless.png" {
		t.Fatalf("resolveArtwork(textless_only) = %+v, want textless /textless.png", art)
	}

	// Falls back cleanly to original when no textless variant exists.
	svcNoTextless := New(nil, Options{
		Images: images,
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{Posters: []Variant{{Path: "/original.png", Language: "en"}}}, nil
		},
	})
	art = svcNoTextless.resolveArtwork(ctx, nil, title, cfg, "en", true, artworkTargetPoster)
	if art.PosterTextless || art.Poster != "/original.png" {
		t.Fatalf("resolveArtwork fallback = %+v, want /original.png", art)
	}
}

func TestShadeBandMatteSolidBaseAndFade(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 100, 200))
	for y := range 200 {
		for x := range 100 {
			dst.SetRGBA(x, y, color.RGBA{R: 200, G: 200, B: 200, A: 255})
		}
	}
	under := image.NewRGBA(dst.Bounds())
	copy(under.Pix, dst.Pix)
	band := ShadeBand{Matte: 0.20, Height: 0.30, Opacity: 1.0, Fade: "smooth"}
	paintShadeBands(dst, under, &DesignLayers{BottomShade: &band}, nil, false)

	// Inside the solid 20% bottom matte (rows 160..199): pure black.
	bottom := dst.RGBAAt(50, 195)
	if bottom.R > 2 || bottom.G > 2 || bottom.B > 2 {
		t.Fatalf("matte bottom pixel = %+v, want ~black", bottom)
	}
	// Inside the matte top edge (row 165): still pure black.
	midMatte := dst.RGBAAt(50, 165)
	if midMatte.R > 2 {
		t.Fatalf("matte mid pixel = %+v, want ~black", midMatte)
	}
	// Above the matte+fade (row 20): untouched light gray.
	top := dst.RGBAAt(50, 20)
	if top.R < 195 {
		t.Fatalf("above fade pixel = %+v, want untouched ~200", top)
	}
	// Inside the fade (row 130): strictly between black and 200.
	fade := dst.RGBAAt(50, 130)
	if fade.R <= 5 || fade.R >= 195 {
		t.Fatalf("mid fade pixel = %+v, want intermediate gray", fade)
	}
}

func TestArtFrameShiftAndBorderAndValidation(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 100, 150))
	for y := range 150 {
		for x := range 100 {
			dst.SetRGBA(x, y, color.RGBA{R: 120, G: 180, B: 220, A: 255})
		}
	}
	applyArtFrame(dst, &ArtFrame{Zoom: 1, ShiftY: -0.10})
	// Bottom rows exposed by shifting upward should be filled black.
	if got := dst.RGBAAt(50, 148); got.R != 0 || got.G != 0 || got.B != 0 {
		t.Fatalf("exposed bottom pixel = %+v, want black", got)
	}
	if got := dst.RGBAAt(50, 10); got.R != 120 {
		t.Fatalf("shifted art pixel = %+v, want original color", got)
	}

	paintPosterBorder(dst, &BorderLayer{Width: 10, Color: "#ff0000"})
	if got := dst.RGBAAt(0, 0); got.R != 255 || got.G != 0 || got.B != 0 {
		t.Fatalf("border corner pixel = %+v, want red", got)
	}
	if got := dst.RGBAAt(99, 149); got.R != 255 || got.G != 0 || got.B != 0 {
		t.Fatalf("border opposite corner = %+v, want red", got)
	}

	if err := validateDesignLayers(&DesignLayers{Frame: &ArtFrame{Zoom: 3.0}}); err == nil {
		t.Fatal("expected out-of-range zoom error")
	}
	if err := validateDesignLayers(&DesignLayers{Border: &BorderLayer{Width: 50}}); err == nil {
		t.Fatal("expected out-of-range border width error")
	}
	if err := validateDesignLayers(&DesignLayers{BottomShade: &ShadeBand{Matte: 0.9, Height: 0.2, Opacity: 1}}); err == nil {
		t.Fatal("expected out-of-range matte error")
	}
}

func TestLogoBoxRecolorAndAlign(t *testing.T) {
	logo := image.NewNRGBA(image.Rect(0, 0, 80, 40))
	for y := 10; y < 30; y++ {
		for x := 20; x < 60; x++ {
			logo.SetNRGBA(x, y, color.NRGBA{R: 10, G: 20, B: 200, A: 255})
		}
	}

	canvasWhite := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasWhite, logo, LogoBox{
		MaxWidth: 0.5, MaxHeight: 0.2, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "white",
	}, color.NRGBA{R: 255, G: 0, B: 0, A: 255})
	mid := canvasWhite.RGBAAt(100, 240)
	if mid.R != 255 || mid.G != 255 || mid.B != 255 || mid.A != 255 {
		t.Fatalf("white recolor center = %+v, want white", mid)
	}

	canvasLeft := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasLeft, logo, LogoBox{
		MaxWidth: 0.8, MaxHeight: 0.1, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "hex", ColorHex: "#ff0000", HAlign: "left",
	}, color.NRGBA{})
	canvasRight := image.NewRGBA(image.Rect(0, 0, 200, 300))
	paintLogoBoxImage(canvasRight, logo, LogoBox{
		MaxWidth: 0.8, MaxHeight: 0.1, Bottom: 0.1, CapHeight: 0.2,
		ColorMode: "hex", ColorHex: "#ff0000", HAlign: "right",
	}, color.NRGBA{})
	if alphaBounds(canvasLeft).Min.X >= alphaBounds(canvasRight).Min.X {
		t.Fatalf("expected left-aligned logo (%d) left of right-aligned (%d)",
			alphaBounds(canvasLeft).Min.X, alphaBounds(canvasRight).Min.X)
	}
	rPix := canvasLeft.RGBAAt(alphaBounds(canvasLeft).Min.X+5, alphaBounds(canvasLeft).Min.Y+5)
	if rPix.R != 255 || rPix.G != 0 || rPix.B != 0 {
		t.Fatalf("hex recolor pixel = %+v, want red", rPix)
	}
}

func TestDarkMatteAndLogolessPresetsValidateAndRender(t *testing.T) {
	ctx := context.Background()
	poster := solidPNGBytes(t, 200, 300, color.NRGBA{R: 40, G: 70, B: 110, A: 255})
	logo := solidPNGBytes(t, 120, 40, color.NRGBA{R: 255, G: 200, B: 50, A: 255})
	svc := New(nil, Options{
		Images: staticOverlayImages{images: map[string][]byte{
			"/textless.png": poster,
			"/logo.png":     logo,
		}},
		Variants: func(context.Context, *core.Title, string) (Artwork, error) {
			return Artwork{Posters: []Variant{{Path: "/textless.png", Language: ""}}}, nil
		},
	})
	title := &core.Title{
		Key: core.MovieKey(99), Type: core.TypeMovie, Title: "Test Movie",
		PosterPath: "/textless.png", LogoPath: "/logo.png",
	}
	for _, id := range []string{"dark_matte", "logoless_clean", "logoless_border"} {
		cfg, ok := ApplyPreset(Settings{}, id)
		if !ok {
			t.Fatalf("missing preset %q", id)
		}
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("preset %q invalid: %v", id, err)
		}
		data, ct, err := svc.PosterSized(context.WithValue(ctx, previewSettingsKey{}, cfg), nil, title, "en", 500)
		if err != nil || len(data) == 0 || ct == "" {
			t.Fatalf("preset %q render failed: len=%d ct=%q err=%v", id, len(data), ct, err)
		}
	}
}

func TestCreditsIconsValidateAndRender(t *testing.T) {
	ctx := context.Background()
	icons := []string{"film", "star", "clapper", "popcorn", "sparkles", "ticket"}
	for _, icon := range icons {
		cfg := normalizeSettings(Settings{
			Enabled: true,
			Canvas:  &CanvasDesign{CreditsIcon: icon, CreditsBackdrop: "filled"},
		})
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("credits icon %q invalid: %v", icon, err)
		}
		glyph := loadCreditsGlyph(ctx, icon, 24)
		if glyph == nil || glyph.Bounds().Empty() {
			t.Fatalf("credits icon %q failed to rasterize", icon)
		}
	}
	if err := validateSettings(normalizeSettings(Settings{Enabled: true, Canvas: &CanvasDesign{CreditsIcon: "text"}})); err != nil {
		t.Fatalf("credits icon text invalid: %v", err)
	}
}

func TestQualityIconStylesValidateAndRender(t *testing.T) {
	ctx := context.Background()
	tokens := []string{"4K", "1080P", "DV", "HDR10+", "ATMOS", "DTS:X", "REMUX", "IMAX"}
	for _, tok := range tokens {
		glyph := loadQualityGlyph(ctx, tok, 20)
		if glyph == nil || glyph.Bounds().Empty() {
			t.Fatalf("quality token %q failed to rasterize", tok)
		}
	}

	poster := solidPNGBytes(t, 200, 300, color.NRGBA{R: 25, G: 35, B: 55, A: 255})
	svc := New(nil, Options{
		Images: staticOverlayImages{images: map[string][]byte{"/p.png": poster}},
	})
	title := &core.Title{Key: core.MovieKey(101), Type: core.TypeMovie, Title: "Icon Test", PosterPath: "/p.png"}
	styles := []string{
		QualityStyleIconRow,
		QualityStyleMediaBadges,
		QualityStyleGlassStack,
		QualityStyleMinimalIcons,
	}
	for _, style := range styles {
		cfg := normalizeSettings(Settings{
			Enabled:      true,
			Quality:      true,
			QualityStyle: style,
			Status:       true,
			RibbonShape:  RibbonShapeNotch,
		})
		if err := validateSettings(cfg); err != nil {
			t.Fatalf("quality style %q invalid: %v", style, err)
		}
		elems := PosterElements{
			QualityTokens: []string{"4K", "DV", "ATMOS"},
			StatusLabels:  []string{"NEW"},
		}
		plan, err := svc.planTopZone(500, 750, elems, cfg, 1.0)
		if err != nil {
			t.Fatalf("planTopZone(%q): %v", style, err)
		}
		if plan.qualityRect.Empty() {
			t.Fatalf("style %q produced empty qualityRect", style)
		}
		if !plan.ribbonRect.Empty() && plan.qualityRect.Overlaps(plan.ribbonRect) {
			t.Fatalf("style %q qualityRect %v overlaps ribbonRect %v", style, plan.qualityRect, plan.ribbonRect)
		}
		data, ct, err := svc.PosterSized(context.WithValue(ctx, previewSettingsKey{}, cfg), nil, title, "en", 500)
		if err != nil || len(data) == 0 || ct == "" {
			t.Fatalf("style %q render failed: len=%d ct=%q err=%v", style, len(data), ct, err)
		}
	}
}

package overlays

import (
	"bytes"
	"context"
	"image"
	"testing"
)

func TestCreditsCanvasValidationAndVisibility(t *testing.T) {
	cfg := Settings{Canvas: &CanvasDesign{Objects: map[string]ObjectPlacement{"credits": {}}}}
	if !cfg.hasCreditsLayer() {
		t.Fatal("credits layer not recognized")
	}
	if !cfg.hasDesign() {
		t.Fatal("visible credits layer should make a design")
	}
	if err := validateCanvas(&CanvasDesign{Objects: map[string]ObjectPlacement{"credits": {}}, CreditsIcon: "film", CreditsBackdrop: "frosted", CreditsLocal: true}); err != nil {
		t.Fatal(err)
	}
	if err := validateCanvas(&CanvasDesign{CreditsIcon: "flash"}); err == nil {
		t.Fatal("expected invalid icon")
	}
	if err := validateCanvas(&CanvasDesign{CreditsBackdrop: "opaque"}); err == nil {
		t.Fatal("expected invalid backdrop")
	}
}

func TestCreditsPaintAndPreview(t *testing.T) {
	s := New(nil, Options{})
	cfg := Settings{Enabled: true, Canvas: &CanvasDesign{Objects: map[string]ObjectPlacement{"credits": {}}}}
	paint := func(ctx context.Context, scene string) []byte {
		t.Helper()
		dst := image.NewRGBA(image.Rect(0, 0, 500, 750))
		if err := s.paintStudio(ctx, dst, PosterElements{CreditsScene: scene}, nil, nil, cfg); err != nil {
			t.Fatal(err)
		}
		return dst.Pix
	}
	ctx := context.Background()
	blank := paint(ctx, "")
	if !bytes.Equal(blank, make([]byte, len(blank))) {
		t.Fatal("unexpected badge on movie without keyword")
	}
	film := paint(ctx, "post")
	if bytes.Equal(blank, film) {
		t.Fatal("missing badge")
	}
	cfg.Canvas.CreditsIcon = "text"
	if bytes.Equal(film, paint(ctx, "post")) {
		t.Fatal("text mode still renders film icon")
	}
	cfg.Canvas.Objects["credits"] = ObjectPlacement{Hidden: true}
	if !bytes.Equal(blank, paint(ctx, "mid")) {
		t.Fatal("hidden badge rendered")
	}
	cfg.Canvas.Objects["credits"] = ObjectPlacement{}
	preview := &canvasPreview{}
	paint(context.WithValue(ctx, canvasPreviewKey{}, preview), "")
	if len(preview.Layers) != 1 || !preview.Layers[0].Sample || preview.Layers[0].ID != "credits" {
		t.Fatalf("incorrect sample layers %d", len(preview.Layers))
	}
}

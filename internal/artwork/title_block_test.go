package artwork

import (
	"image"
	"image/color"
	"testing"
)

func TestTitleBlockKeepsLongLabelInside(t *testing.T) {
	for _, width := range []int{150, 200, 300, 600} {
		dst := image.NewRGBA(image.Rect(0, 0, width, width*3/2))
		drawTitleBlock(dst, "Louisiana at Jax State", "NCAAF · Dec 23 10:00 PM", color.RGBA{120, 80, 30, 255}, 0.5, false)
		drawn := false
		for y := range dst.Rect.Dy() {
			for x := range width {
				if dst.RGBAAt(x, y).A == 0 {
					continue
				}
				drawn = true
				if margin := width / 25; x < margin || x >= width-margin {
					t.Fatalf("%d px poster draws at column %d", width, x)
				}
			}
		}
		if !drawn {
			t.Fatalf("%d px poster has no text", width)
		}
	}
}

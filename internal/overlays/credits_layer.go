package overlays

import (
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"golang.org/x/image/font"
)

func (v Settings) hasCreditsLayer() bool {
	if v.Canvas == nil {
		return false
	}
	_, ok := v.Canvas.Objects["credits"]
	return ok
}

func (s *Service) paintCreditsScene(dst *image.RGBA, scene string, canvas *CanvasDesign, tint, accent color.NRGBA, scale float64) error {
	if canvas == nil {
		return nil
	}
	label := map[string]string{"mid": "MID-CREDITS", "post": "POST-CREDITS", "both": "MID + POST-CREDITS", "unknown": "CREDITS SCENE"}[strings.ToLower(scene)]
	if label == "" {
		return nil
	}
	sc := func(n float64) int { return max(1, int(math.Round(n*scale))) }
	face, err := s.renderFace(math.Max(11, 14*scale))
	if err != nil {
		return err
	}
	defer face.Close()
	label = rowtext.Template(label).Render(rowtext.Locale(), label)
	icon := canvas.CreditsIcon
	if icon == "" {
		icon = "film"
	}
	iconW := sc(18)
	if icon == "text" {
		iconW = 0
	}
	textW := font.MeasureString(face, label).Ceil()
	h := face.Metrics().Height.Ceil() + sc(16)
	w := textW + iconW + sc(38)

	// Kometa's MediaStinger default anchors the badge at the top right.
	x, y := dst.Bounds().Dx()-w-sc(18), sc(18)
	rect := image.Rect(x, y, x+w, y+h)
	backdrop := canvas.CreditsBackdrop
	if backdrop == "" {
		backdrop = "filled"
	}
	fill := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 220}
	switch backdrop {
	case "none":
		fill.A = 0
	case "filled":
		fill = accent
		fill.A = 245
	}
	if fill.A > 0 {
		border := color.NRGBA{}
		borderWidth := 0
		if backdrop == "frosted" {
			borderWidth = 1
			border = color.NRGBA{R: 255, G: 255, B: 255, A: 86}
		}
		paintCanvasPlate(dst, rect, sc(8), fill, border, borderWidth)
	}
	ink := color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	iconRect := image.Rect(rect.Min.X+sc(10), rect.Min.Y+sc(8), rect.Min.X+sc(10)+iconW, rect.Max.Y-sc(8))
	if fill.A > 0 {
		ink = readableInk(fill)
	}
	if iconW > 0 {
		drawCreditsIcon(dst, iconRect, icon, ink)
	}
	textRect := image.Rect(iconRect.Max.X+sc(6), rect.Min.Y, rect.Max.X-sc(10), rect.Max.Y)
	drawAlignedText(dst, face, label, textRect, 0, "left", ink, backdrop == "none")
	return nil
}

func drawCreditsIcon(dst *image.RGBA, r image.Rectangle, kind string, ink color.NRGBA) {
	if kind == "star" {
		cx, cy := r.Min.X+r.Dx()/2, r.Min.Y+r.Dy()/2
		rad := min(r.Dx(), r.Dy()) / 2
		pts := make([]image.Point, 10)
		for i := range pts {
			a := -math.Pi/2 + float64(i)*math.Pi/5
			rr := rad
			if i%2 == 1 {
				rr = int(float64(rad) * 0.42)
			}
			pts[i] = image.Pt(cx+int(math.Cos(a)*float64(rr)), cy+int(math.Sin(a)*float64(rr)))
		}
		for i := range pts {
			drawCreditsLine(dst, pts[i], pts[(i+1)%len(pts)], ink)
		}
		return
	}
	// Filmstrip with perforations, drawn from vector rectangles.
	rounded(dst, r, max(1, r.Dx()/8), ink)
	inner := r.Inset(max(1, r.Dx()/7))
	draw.Draw(dst, inner, image.NewUniform(color.NRGBA{A: 0}), image.Point{}, draw.Src)
	for i := 1; i <= 3; i++ {
		x := r.Min.X + i*r.Dx()/4
		draw.Draw(dst, image.Rect(x, r.Min.Y+1, x+1, r.Max.Y-1), image.NewUniform(ink), image.Point{}, draw.Src)
	}
}
func drawCreditsLine(dst *image.RGBA, a, b image.Point, c color.NRGBA) {
	dx, dy := b.X-a.X, b.Y-a.Y
	steps := max(dx, -dx, dy, -dy, 1)
	for i := 0; i <= steps; i++ {
		x := a.X + dx*i/steps
		y := a.Y + dy*i/steps
		if image.Pt(x, y).In(dst.Bounds()) {
			dst.Set(x, y, c)
		}
	}
}

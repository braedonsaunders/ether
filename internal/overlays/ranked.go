package overlays

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strconv"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

//go:embed anton.ttf
var rankDisplayFont []byte

type rankedLayout uint8

const (
	rankedInsetPoster rankedLayout = iota
	rankedWide
)

// Ranked shares the existing bounded, coalescing durable overlay cache. It is
// invoked only on an authorized image request, never during row construction.
func (s *Service) Ranked(ctx context.Context, source []byte, rank int, wide bool, widths ...int) ([]byte, string, error) {
	layout := rankedInsetPoster
	if wide {
		layout = rankedWide
	}
	return s.ranked(ctx, source, rank, layout, widths...)
}

// RankedPoster keeps the full-bleed portrait and draws the number inside it.
func (s *Service) RankedPoster(ctx context.Context, source []byte, rank, width int) ([]byte, string, error) {
	return s.ranked(ctx, source, rank, rankedInsetPoster, width)
}

func (s *Service) ranked(ctx context.Context, source []byte, rank int, layout rankedLayout, widths ...int) ([]byte, string, error) {
	if rank < 1 || rank > 10 {
		return nil, "", errors.New("invalid rank")
	}
	wide := layout == rankedWide
	baseWidth := 500
	if wide {
		baseWidth = 960
	}
	width := baseWidth
	if len(widths) > 0 && widths[0] > baseWidth {
		width = kitimages.PosterWidthBucket(widths[0])
		if !wide {
			width = min(width, 2666)
		}
	}
	render := func(ctx context.Context) ([]byte, error) {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(source))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
			return nil, errors.New("invalid ranked poster dimensions")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		img, _, err := image.Decode(bytes.NewReader(source))
		if err != nil {
			return nil, err
		}
		dst := rankedComposite(img, rank, layout, width)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var out bytes.Buffer
		err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 88})
		return out.Bytes(), err
	}
	if kitimages.NoStore(ctx) {
		data, err := render(ctx)
		return data, "image/jpeg", err
	}
	hash := sha256.New()
	_, _ = hash.Write(source)
	if layout == rankedInsetPoster {
		_, _ = fmt.Fprintf(hash, "ranked-inset-v2:anton:%d:%d:jpeg88", rank, width)
	} else {
		_, _ = fmt.Fprintf(hash, "ranked-v6:anton:%d:%t:%d:jpeg88", rank, wide, width)
	}
	data, err := s.generated.get(ctx, hex.EncodeToString(hash.Sum(nil)), render)
	return data, "image/jpeg", err
}

func rankedComposite(poster image.Image, rank int, layout rankedLayout, w int) *image.RGBA {
	wide := layout == rankedWide
	baseWidth, h := 500, w*3/2
	if wide {
		baseWidth, h = 960, w*9/16
	}
	scale := func(x int) int { return x * w / baseWidth }
	area := func(x0, y0, x1, y1 int) image.Rectangle {
		return image.Rect(scale(x0), scale(y0), scale(x1), scale(y1))
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	if layout == rankedInsetPoster {
		scaleRankedCover(dst, poster)
		paintRankedCornerScrim(dst)
		// Left-aligned inside the bottom-left safe area with room for rounded
		// corners and double-digit 10 without clipping.
		rankedInsetNumber(dst, rank, area(28, 464, 232, 690))
		return dst
	}
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.RGBA{14, 15, 19, 255}), image.Point{}, draw.Src)
	if poster.Bounds().Dx() > poster.Bounds().Dy() {
		// Fill the card from the backdrop and keep a dark rank area legible.
		scaleRankedCover(dst, poster)
		for x := 0; x < w; x++ {
			alpha := uint8(190 * (1 - float64(x)/float64(w)))
			draw.Draw(dst, image.Rect(x, 0, x+1, h), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
		}
		rankedNumber(dst, rank, area(20, 20, 330, 520))
		return dst
	}
	rect := area(600, 0, 960, 540)
	rankedNumber(dst, rank, area(20, 20, 650, 540))
	// Soft shadow belongs behind the poster, not on its title treatment.
	shadow := scale(24)
	for x := max(0, rect.Min.X-shadow); x < rect.Min.X; x++ {
		alpha := uint8(85 * float64(x-(rect.Min.X-shadow)) / float64(shadow))
		draw.Draw(dst, image.Rect(x, rect.Min.Y, rect.Min.X, rect.Max.Y), image.NewUniform(color.NRGBA{A: alpha}), image.Point{}, draw.Over)
	}
	xdraw.CatmullRom.Scale(dst, rect, poster, poster.Bounds(), draw.Over, nil)
	return dst
}

// paintRankedCornerScrim paints a smooth quadratic bottom-left radial dark
// contrast scrim so white rank numerals stay crisp on bright posters while
// leaving the top, center, and right regions completely untouched.
func paintRankedCornerScrim(dst *image.RGBA) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return
	}
	const scrimR, scrimG, scrimB = 8, 11, 18
	cx := 0.14 * float64(w)
	cy := 0.92 * float64(h)
	rx := 0.46 * float64(w)
	ry := 0.42 * float64(h)
	startY := max(0, int(math.Floor(cy-ry)))
	endX := min(w, int(math.Ceil(cx+rx)))
	for y := startY; y < h; y++ {
		dy := 0.0
		if fy := float64(y); fy < cy {
			dy = (cy - fy) / ry
		}
		rowOff := (y - dst.Rect.Min.Y) * dst.Stride
		for x := 0; x < endX; x++ {
			dx := 0.0
			if fx := float64(x); fx > cx {
				dx = (fx - cx) / rx
			}
			dist := math.Hypot(dx, dy)
			if dist >= 1 {
				continue
			}
			t := 1 - dist
			a := int(math.Round(220 * t * t))
			if a <= 0 {
				continue
			}
			inv := 255 - a
			off := rowOff + (x-dst.Rect.Min.X)*4
			dst.Pix[off] = uint8((scrimR*a + int(dst.Pix[off])*inv + 127) / 255)
			dst.Pix[off+1] = uint8((scrimG*a + int(dst.Pix[off+1])*inv + 127) / 255)
			dst.Pix[off+2] = uint8((scrimB*a + int(dst.Pix[off+2])*inv + 127) / 255)
			dst.Pix[off+3] = 255
		}
	}
}

// rankedInsetNumber paints a left-aligned, bold solid-white numeral with a
// crisp dark outer stroke and soft bottom-right drop shadow inside area.
func rankedInsetNumber(dst *image.RGBA, rank int, area image.Rectangle) {
	parsed, err := opentype.Parse(rankDisplayFont)
	if err != nil {
		return
	}
	text := strconv.Itoa(rank)
	radius := max(3, dst.Bounds().Dx()/110)
	shadowX := max(2, dst.Bounds().Dx()/100)
	shadowY := max(3, dst.Bounds().Dx()/80)
	availW := max(1, area.Dx()-(2*radius+shadowX))
	availH := max(1, area.Dy()-(2*radius+shadowY))

	size := float64(area.Dy()) * 1.4
	var face font.Face
	var bounds fixed.Rectangle26_6
	for {
		face, err = opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			return
		}
		bounds, _ = font.BoundString(face, text)
		if ((bounds.Max.Y-bounds.Min.Y).Ceil() <= availH && (bounds.Max.X-bounds.Min.X).Ceil() <= availW) || size <= 8 {
			break
		}
		_ = face.Close()
		size *= .97
	}
	defer face.Close()

	x := area.Min.X + radius - bounds.Min.X.Floor()
	y := area.Max.Y - radius - shadowY - bounds.Max.Y.Ceil()
	mask := image.NewAlpha(dst.Bounds())
	d := font.Drawer{Dst: mask, Face: face, Src: image.White}
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx*dx+dy*dy <= radius*radius {
				d.Dot = fixed.P(x+dx, y+dy)
				d.DrawString(text)
			}
		}
	}
	// Soft bottom-right drop shadow behind the stroke.
	draw.DrawMask(dst, dst.Bounds(), image.NewUniform(color.NRGBA{R: 4, G: 6, B: 10, A: 115}), image.Point{}, mask, image.Pt(-shadowX, -shadowY), draw.Over)
	// Crisp dark outer stroke for strong edge separation on any poster.
	draw.DrawMask(dst, dst.Bounds(), image.NewUniform(color.NRGBA{R: 10, G: 12, B: 18, A: 230}), image.Point{}, mask, image.Point{}, draw.Over)
	// Solid high-contrast white fill.
	inner := image.NewAlpha(dst.Bounds())
	d.Dst = inner
	d.Dot = fixed.P(x, y)
	d.DrawString(text)
	draw.DrawMask(dst, dst.Bounds(), image.NewUniform(color.RGBA{R: 255, G: 255, B: 255, A: 255}), image.Point{}, inner, image.Point{}, draw.Over)
}

func scaleRankedCover(dst *image.RGBA, source image.Image) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	bounds := source.Bounds()
	cropW := max(1, bounds.Dy()*w/h)
	cropH := max(1, bounds.Dx()*h/w)
	if cropW < bounds.Dx() {
		bounds.Min.X += (bounds.Dx() - cropW) / 2
		bounds.Max.X = bounds.Min.X + cropW
	} else {
		bounds.Min.Y += (bounds.Dy() - cropH) / 2
		bounds.Max.Y = bounds.Min.Y + cropH
	}
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), source, bounds, draw.Src, nil)
}

// Heavy, right-aligned display numerals with an outer stroke and shaded fill.
func rankedNumber(dst *image.RGBA, rank int, area image.Rectangle) {
	parsed, err := opentype.Parse(rankDisplayFont)
	if err != nil {
		return
	}
	text := strconv.Itoa(rank)
	size := float64(area.Dy()) * 1.4
	var face font.Face
	var bounds fixed.Rectangle26_6
	for {
		face, err = opentype.NewFace(parsed, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
		if err != nil {
			return
		}
		bounds, _ = font.BoundString(face, text)
		if (bounds.Max.Y-bounds.Min.Y).Ceil() <= area.Dy()-12 && (bounds.Max.X-bounds.Min.X).Ceil() <= area.Dx()-12 {
			break
		}
		_ = face.Close()
		size *= .97
	}
	defer face.Close()
	x := area.Max.X - 8 - bounds.Max.X.Ceil()
	y := area.Max.Y - 8 - bounds.Max.Y.Ceil()
	radius := max(4, dst.Bounds().Dx()/90)
	mask := image.NewAlpha(dst.Bounds())
	d := font.Drawer{Dst: mask, Face: face, Src: image.White}
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			if dx*dx+dy*dy <= radius*radius {
				d.Dot = fixed.P(x+dx, y+dy)
				d.DrawString(text)
			}
		}
	}
	draw.DrawMask(dst, dst.Bounds(), image.NewUniform(color.RGBA{205, 209, 220, 255}), image.Point{}, mask, image.Point{}, draw.Over)
	fill := image.NewRGBA(dst.Bounds())
	for y := 0; y < dst.Bounds().Dy(); y++ {
		v := uint8(12 + 27*(1-float64(y)/float64(dst.Bounds().Dy())))
		draw.Draw(fill, image.Rect(0, y, dst.Bounds().Dx(), y+1), image.NewUniform(color.RGBA{v, v + 2, v + 5, 255}), image.Point{}, draw.Src)
	}
	inner := image.NewAlpha(dst.Bounds())
	d.Dst = inner
	d.Dot = fixed.P(x, y)
	d.DrawString(text)
	draw.DrawMask(dst, dst.Bounds(), fill, image.Point{}, inner, image.Point{}, draw.Over)
}

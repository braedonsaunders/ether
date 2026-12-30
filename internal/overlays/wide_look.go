package overlays

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
	"golang.org/x/image/draw"
)

// wideContent is what a title brings to a wide card.
type wideContent struct {
	label string
	genre string
	year  int
	score int // out of 100
	logo  image.Image
	title string // typed where there is no logo
}

// wideLook is a wide card laid out: where the logo, the badge and the
// details line go so that none of them touches another. Sizes are given for
// a card 563 pixels high and scale with it.
type wideLook struct {
	set    landscapelook.Settings
	layers *DesignLayers
	b      image.Rectangle
	k      float64
	raise  int // height of a plate across the foot

	logo     image.Image
	logoFrom image.Rectangle
	logoRect image.Rectangle
	title    []string
	titleTxt *labelText
	titleAt  []image.Point

	parts     []widePart
	partsTxt  *labelText
	partsRect image.Rectangle

	badge     string
	badgeTxt  *labelText
	badgeRect image.Rectangle
	// bare is the art behind the badge before any shade: the badge takes its
	// colour from the picture, not from what darkens it.
	bare *image.RGBA
}

// widePart is a piece of the details line: text, or the mark before one.
type widePart struct {
	text string
	mark string // "", "bullet" or "pip"
	x    int    // from the line's left end
	w    int
}

const (
	wideMargin     = 55  // left edge of everything
	wideFar        = 45  // right edge
	wideFoot       = 43  // under the bottom row
	wideTop        = 42  // over the top row
	wideApart      = 32  // least space between a line and a logo in one row
	wideLogoWidth  = 420 // the box a logo is fitted to
	wideLogoHeight = 168.9
	wideLogoOnTop  = .8 // of that height in the top row
)

func (l *wideLook) px(v float64) int { return int(math.Round(v * l.k)) }

func or(v, fallback float64) float64 {
	if v == 0 {
		return fallback
	}
	return v
}

func (s *Service) planWideLook(dst *image.RGBA, set landscapelook.Settings, c wideContent, score *InfoLine) (*wideLook, error) {
	bounds := dst.Bounds()
	l := &wideLook{set: set, b: bounds, k: float64(bounds.Dy()) / 563, layers: &DesignLayers{Font: set.Font, Info: score}}
	if score != nil && score.Kind == "bar" {
		// Everything in the bottom row stands on the plate, which prints
		// the line itself.
		l.raise = int(math.Round((score.Plate.Height + score.Plate.Bottom) * float64(bounds.Dy())))
	}
	if l.layers.Font == "" {
		l.layers.Font = "inter"
	}
	where := set.LogoAnchor
	if where == "" {
		where = "left"
	}
	top := set.LogoTop || strings.HasPrefix(where, "top-")
	side := strings.TrimPrefix(where, "top-")
	if err := s.fitWideLogo(l, c, top, side); err != nil {
		return nil, err
	}
	if err := s.fitWideDetails(l, c, top, side); err != nil {
		return nil, err
	}
	if err := s.fitWideBadge(l, c, top, side); err != nil {
		return nil, err
	}
	if l.badge != "" {
		l.bare = image.NewRGBA(l.badgeRect.Inset(-l.badgeRect.Dy()).Intersect(bounds))
		draw.Draw(l.bare, l.bare.Rect, dst, l.bare.Rect.Min, draw.Src)
	}
	return l, nil
}

// fitWideLogo fits the logo, or the typed title standing in for one, to its
// box and stands it in its corner.
func (s *Service) fitWideLogo(l *wideLook, c wideContent, top bool, side string) error {
	w, h := float64(l.b.Dx()), float64(l.b.Dy())
	scale := or(l.set.LogoScale, 1)
	maxW, maxH := wideLogoWidth*l.k, wideLogoHeight*l.k
	if l.set.LogoWidth > 0 {
		maxW = l.set.LogoWidth * w
	}
	if l.set.LogoHeight > 0 {
		maxH = l.set.LogoHeight * h
	}
	maxW, maxH = maxW*scale, maxH*scale
	if top {
		maxH *= wideLogoOnTop
	}
	maxW, maxH = min(maxW, w-(wideMargin+wideFar)*l.k), math.Floor(maxH)
	var tw, th int
	switch {
	case c.logo != nil:
		l.logo, l.logoFrom = c.logo, solidBounds(c.logo)
		if l.logoFrom.Empty() {
			return nil
		}
		r := min(maxW/float64(l.logoFrom.Dx()), maxH/float64(l.logoFrom.Dy()))
		tw, th = max(1, int(math.Round(float64(l.logoFrom.Dx())*r))), max(1, int(math.Round(float64(l.logoFrom.Dy())*r)))
	case strings.TrimSpace(c.title) != "":
		size := math.Floor(48 * scale * l.k)
		if top {
			size = math.Floor(size * wideLogoOnTop)
		}
		var err error
		for one := true; size > 8; size-- {
			if l.titleTxt, err = s.titleLabelText(l.layers.Font, c.title, size); err != nil {
				return err
			}
			l.title = wrapWideTitle(l.titleTxt, c.title, int(maxW))
			wide := 0.0
			for _, line := range l.title {
				wide = max(wide, l.titleTxt.width(line))
			}
			if tw = int(wide); len(l.title) <= 2 && tw <= int(maxW) && !(one && len(l.title) > 1) {
				break
			}
			if one { // more than one line starts at a smaller size
				one, size = false, math.Floor(size*.65)+1
			}
		}
		step := int(math.Round(size * 1.15))
		capHeight := int(math.Round(size * .73))
		th = capHeight + step*(len(l.title)-1)
		l.titleAt = make([]image.Point, len(l.title))
		for i, line := range l.title {
			x := 0
			switch side {
			case "center":
				x = (tw - int(l.titleTxt.width(line))) / 2
			case "right":
				x = tw - int(l.titleTxt.width(line))
			}
			l.titleAt[i] = image.Pt(x, capHeight+step*i)
		}
	default:
		return nil
	}
	x, y := l.px(wideMargin), l.b.Dy()-l.px(wideFoot)-th
	if l.raise > 0 {
		y = l.b.Dy() - l.raise - l.px(18) - th
	}
	switch side {
	case "center":
		x = (l.b.Dx() - tw) / 2
	case "right":
		x = l.b.Dx() - l.px(wideFar) - tw
	}
	if top {
		y = l.px(wideTop)
	}
	l.logoRect = image.Rect(x, y, x+tw, y+th).Add(l.b.Min)
	return nil
}

// titleLabelText is the label font at size, or one that has the title's
// letters where that font does not.
func (s *Service) titleLabelText(font, title string, size float64) (*labelText, error) {
	lt, err := s.labelText(&DesignLayers{Font: font}, size)
	if err != nil || supportsTitle(lt.face, title) {
		return lt, err
	}
	f, err := titleFont(font, title)
	if err != nil {
		return nil, err
	}
	return labelTextFrom(f, size)
}

func wrapWideTitle(lt *labelText, title string, width int) []string {
	words, join := titleWords(strings.Join(strings.Fields(title), " "))
	var lines []string
	line := ""
	for _, word := range words {
		next := word
		if line != "" {
			next = line + join + word
		}
		if line != "" && int(lt.width(next)) > width {
			lines, line = append(lines, line), word
		} else {
			line = next
		}
	}
	return append(lines, line)
}

// fitWideDetails lays out the line and gives up the genre, then the year,
// rather than run into the logo beside it.
func (s *Service) fitWideDetails(l *wideLook, c wideContent, top bool, side string) error {
	where := l.set.DetailsPos
	if where == "" {
		switch {
		case l.set.DetailsAlign != "":
			where = "bottom-" + l.set.DetailsAlign
		case top || side == "center":
			where = "bottom-" + side
		case side == "right":
			where = "bottom-left"
		default:
			where = "bottom-right"
		}
	}
	if l.raise > 0 {
		return nil
	}
	row, align, _ := strings.Cut(where, "-")
	if l.set.DetailsCenter {
		align = "center"
	}
	fields := l.set.Details
	if fields == nil {
		fields = []string{"genre", "year", "score"}
	}
	for size := math.Floor(32 * or(l.set.DetailsScale, 1) * l.k); ; {
		lt, err := s.labelText(l.layers, max(6, size))
		if err != nil {
			return err
		}
		l.parts, l.partsTxt = l.wideParts(lt, c, fields, max(6, size)), lt
		if len(l.parts) == 0 {
			l.partsRect = image.Rectangle{}
			return nil
		}
		last := l.parts[len(l.parts)-1]
		w, h := last.x+last.w, int(math.Round(size*.75))
		x := l.px(wideMargin)
		switch align {
		case "center":
			x = (l.b.Dx() - w) / 2
		case "right":
			x = l.b.Dx() - l.px(wideFar) - w
		}
		y := l.b.Dy() - l.px(wideFoot) - h
		if row == "top" {
			y = l.px(wideTop)
		}
		l.partsRect = image.Rect(x, y, x+w, y+h).Add(l.b.Min)
		if l.logoRect.Empty() || (row == "top") != top {
			return nil
		}
		// In the logo's own spot the two stack: the logo stands on the line,
		// or the line hangs under the logo.
		if align == side || l.set.DetailsCenter && l.partsRect.Inset(-l.px(wideApart)).Overlaps(l.logoRect) {
			if top {
				l.partsRect = l.partsRect.Add(image.Pt(0, l.logoRect.Max.Y+l.px(26)-l.partsRect.Min.Y))
			} else {
				l.moveLogo(l.partsRect.Min.Y - l.px(26) - l.logoRect.Max.Y)
			}
			return nil
		}
		near := l.partsRect
		near.Min.X -= l.px(wideApart)
		near.Max.X += l.px(wideApart)
		if near.Max.X <= l.logoRect.Min.X || near.Min.X >= l.logoRect.Max.X {
			return nil
		}
		drop := slices.Index(fields, "genre")
		if drop < 0 {
			drop = slices.Index(fields, "year")
		}
		if len(fields) > 1 && drop >= 0 {
			fields = slices.Delete(slices.Clone(fields), drop, drop+1)
			continue
		}
		if size > 14*l.k {
			size--
			continue
		}
		l.parts, l.partsRect = nil, image.Rectangle{}
		return nil
	}
}

func (l *wideLook) moveLogo(dy int) { l.logoRect = l.logoRect.Add(image.Pt(0, dy)) }

func (l *wideLook) wideParts(lt *labelText, c wideContent, fields []string, size float64) []widePart {
	var parts []widePart
	x := 0
	gap := int(math.Round(size * .5))
	for _, field := range fields {
		text, mark := "", l.set.DetailsMark
		switch {
		case field == "genre":
			text = c.genre
		case field == "year" && c.year > 0:
			text = fmt.Sprint(c.year)
		case field == "score" && c.score > 0:
			text, mark = scoreText(c.score, l.set.ScoreOutOf10), l.set.ScoreMark
			if star := strings.TrimSuffix(mark, "-star"); star != mark || mark == "star" {
				text = "★ " + text
				if mark = star; mark == "star" {
					mark = "none"
				}
			}
		}
		if text == "" {
			continue
		}
		if mark == "" {
			mark = "bullet"
		}
		if len(parts) > 0 {
			switch mark {
			case "none":
				x += int(lt.width(" "))
			default:
				w := int(math.Round(size * .31))
				if mark == "pip" {
					w = int(math.Round(size * .19))
				}
				parts = append(parts, widePart{mark: mark, x: x + gap, w: w})
				x += 2*gap + w
			}
		}
		w := int(lt.width(text))
		parts = append(parts, widePart{text: text, x: x, w: w})
		x += w
	}
	return parts
}

// fitWideBadge sizes the badge to its label and keeps it off the logo and
// the details line, moving away from its own edge.
func (s *Service) fitWideBadge(l *wideLook, c wideContent, top bool, side string) error {
	label := sanitizeLabel(c.label)
	if label == "" || l.set.Badge == "off" {
		return nil
	}
	mixed := l.set.BadgeCase == "mixed" || l.set.BadgeCase == "" && l.set.BadgeShape == "chip"
	if !mixed {
		label = strings.ToUpper(label)
	}
	scale := or(l.set.BadgeScale, 1) * l.k
	height := int(math.Round(53 * scale * or(l.set.BadgeHeight, 1)))
	size := math.Floor(27 * scale * or(l.set.BadgeLabelScale, 1))
	pad := int(math.Round(25 * scale * or(l.set.BadgeWidth, 1)))
	most := l.b.Dx() - l.px(wideMargin+wideFar)
	for {
		lt, err := s.labelText(l.layers, max(6, size))
		if err != nil {
			return err
		}
		l.badgeTxt = lt
		if int(lt.width(label))+2*pad <= most || size <= 6 {
			break
		}
		size--
	}
	w := min(most, int(l.badgeTxt.width(label))+2*pad)
	l.badge = label
	anchor := l.set.BadgeAnchor
	if anchor == "" {
		anchor = "top-left"
	}
	inX, inY := int(math.Round(l.set.BadgeX*float64(l.b.Dx()))), int(math.Round(l.set.BadgeY*float64(l.b.Dy())))
	const apart = 25
	x, y := l.px(wideMargin)+inX, l.px(42)+inY
	if l.set.BadgeByLogo {
		anchor = "top-left"
		if !l.logoRect.Empty() {
			anchor = "bottom-" + side
			y = l.logoRect.Min.Y - l.b.Min.Y - l.px(apart) - height - inY
			if top {
				anchor = "top-" + side
				y = l.logoRect.Max.Y - l.b.Min.Y + l.px(25) + inY
			}
		}
	} else if strings.HasPrefix(anchor, "bottom-") {
		y = l.b.Dy() - max(l.px(42), l.raise+l.px(18)) - height - inY
	}
	switch {
	case strings.HasSuffix(anchor, "-right"):
		x = l.b.Dx() - l.px(wideFar) - w - inX
	case strings.HasSuffix(anchor, "-center"):
		x = (l.b.Dx() - w) / 2
	}
	r := image.Rect(x, y, x+w, y+height).Add(l.b.Min)
	for range 2 {
		for i, taken := range []image.Rectangle{l.logoRect, l.partsRect} {
			apart := l.px(25 + 7*float64(i))
			if taken.Empty() || !r.Overlaps(taken.Inset(-l.px(10))) {
				continue
			}
			if strings.HasPrefix(anchor, "bottom-") {
				r = r.Add(image.Pt(0, taken.Min.Y-apart-r.Max.Y))
			} else {
				r = r.Add(image.Pt(0, taken.Max.Y+l.px(25)-r.Min.Y))
			}
		}
	}
	l.badgeRect = r
	return nil
}

// shadeLayers is the card's bands as the shade painter reads them.
func (l *wideLook) shadeLayers() *DesignLayers {
	band := func(tone string, reach, opacity float64, preset [2]float64) *ShadeBand {
		if tone != "black" && tone != "colored" {
			return nil
		}
		v := &ShadeBand{Height: or(reach, preset[0]), Opacity: or(opacity, preset[1]), Fade: "late"}
		if tone == "colored" {
			v.Tint, v.Fade, v.Frost = "poster", "smooth", 1
		}
		return v
	}
	out := &DesignLayers{Tint: l.tint()}
	out.BottomShade = band(l.set.Shade, l.set.ShadeReach, l.set.ShadeOpacity, [2]float64{.45, .828})
	if out.TopShade = band(l.set.TopShade, l.set.TopShadeReach, l.set.TopShadeOpacity, [2]float64{.34, .66}); out.TopShade != nil {
		out.TopShade.WithRibbon = l.set.TopShadeWithBadge
	}
	return out
}

func (l *wideLook) tint() *TintLayer {
	t := defaultTintLayer()
	t.Source = or2(l.set.TintColor, "auto")
	t.Region = or2(l.set.TintRegion, "whole")
	t.Style = or2(l.set.TintStyle, "shade")
	t.Flat = l.set.TintFlat
	t.Saturation = .8 * or(l.set.TintChroma, 1)
	t.Lightness = or(l.set.TintLight, 1)
	return &t
}

func or2(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func (l *wideLook) paintShade(dst, under *image.RGBA, art *artColors) {
	paintShadeBands(dst, under, l.shadeLayers(), art, l.badge != "")
}

// automaticLogoY scales around the lower edge of the solid lettering.
// The editor moves and scales the whole raster, including its shadow.
// Only stack the lettering above the line if their horizontal spans meet.
func (l *wideLook) automaticLogoY(bounds image.Rectangle, x, scale float64) float64 {
	left := x*float64(l.b.Dx()) + scale*float64(l.logoRect.Min.X-bounds.Min.X)
	right := left + scale*float64(l.logoRect.Dx())
	bottom := l.logoRect.Max.Y
	if !l.partsRect.Empty() && !strings.HasPrefix(l.set.DetailsPos, "top-") &&
		left < float64(l.partsRect.Max.X) && right > float64(l.partsRect.Min.X) {
		bottom = min(bottom, l.partsRect.Min.Y-l.px(26))
	}
	return (float64(bottom) - scale*float64(l.logoRect.Max.Y-bounds.Min.Y)) / float64(l.b.Dy())
}

func (l *wideLook) paintLogo(dst *image.RGBA) {
	if l.logoRect.Empty() {
		return
	}
	layer := image.NewRGBA(l.b)
	if l.titleTxt != nil {
		for i, line := range l.title {
			p := l.logoRect.Min.Add(l.titleAt[i])
			l.titleTxt.draw(layer, float64(p.X), float64(p.Y-l.titleTxt.ascent), line, color.NRGBA{255, 255, 255, 255})
		}
	} else {
		from, to := l.logoScale()
		draw.CatmullRom.Scale(layer, to, l.logo, from, draw.Src, nil)
	}
	paintAlphaShadow(dst, layer, l.logoRect, 5*l.k, 3*l.k, .6)
	draw.Draw(dst, l.b, layer, l.b.Min, draw.Over)
}

// logoScale is the part of the logo to draw and where it goes. The logo's faint
// outer glow falls outside its box and is kept, as far as the card reaches:
// a glow far wider than the logo would otherwise be enlarged unseen.
func (l *wideLook) logoScale() (from, to image.Rectangle) {
	from = l.logo.Bounds()
	from.Min.X, from.Max.X, to.Min.X, to.Max.X = scaleSpan(from.Min.X, from.Max.X, l.logoFrom.Min.X, l.logoFrom.Max.X, l.logoRect.Min.X, l.logoRect.Max.X, l.b.Min.X, l.b.Max.X)
	from.Min.Y, from.Max.Y, to.Min.Y, to.Max.Y = scaleSpan(from.Min.Y, from.Max.Y, l.logoFrom.Min.Y, l.logoFrom.Max.Y, l.logoRect.Min.Y, l.logoRect.Max.Y, l.b.Min.Y, l.b.Max.Y)
	return from, to
}

// scaleSpan stretches a line so that its part from in0 to in1 lands on out0 to
// out1, and gives up what then lies beyond the card's edge0 and edge1.
func scaleSpan(all0, all1, in0, in1, out0, out1, edge0, edge1 int) (from0, from1, to0, to1 int) {
	k := float64(out1-out0) / float64(in1-in0)
	spare := 3 * max(1, 1/k) // what the scaler reads beside a pixel
	from0 = max(all0, in0-int(math.Ceil(float64(max(0, out0-edge0))/k+spare)))
	from1 = min(all1, in1+int(math.Ceil(float64(max(0, edge1-out1))/k+spare)))
	return from0, from1, out0 - int(math.Round(float64(in0-from0)*k)), out1 + int(math.Round(float64(from1-in1)*k))
}

// paintAlphaShadow lays a blurred black copy of a layer's shape under it.
func paintAlphaShadow(dst, layer *image.RGBA, area image.Rectangle, sigma, drop, strength float64) {
	pad := int(math.Ceil(sigma*3 + drop))
	r := area.Inset(-pad)
	w, h := r.Dx(), r.Dy()
	if w <= 0 || h <= 0 {
		return
	}
	mask := make([]float64, w*h)
	for y := range h {
		for x := range w {
			if p := image.Pt(r.Min.X+x, r.Min.Y+y); p.In(layer.Rect) {
				mask[y*w+x] = float64(layer.Pix[layer.PixOffset(p.X, p.Y)+3]) / 255
			}
		}
	}
	mask = blurPlane(mask, w, h, sigma)
	down := int(math.Round(drop))
	for y := range h {
		for x := range w {
			if p := image.Pt(r.Min.X+x, r.Min.Y+y+down); p.In(dst.Rect) {
				layPixel(dst, dst.PixOffset(p.X, p.Y), rgbf{}, mask[y*w+x]*strength)
			}
		}
	}
}

// paintWideDetails draws the details line, with the score as a strip or the
// whole line as a plate where the design has it so.
func (s *Service) paintWideDetails(dst, under *image.RGBA, l *wideLook, art *artColors, e PosterElements) error {
	if v := l.layers.Info; v != nil {
		if v.Kind == "bar" {
			return s.paintBarLine(dst, under, l.layers, art, e.Genre, e.Year, e.score100())
		}
		if e.score100() > 0 {
			paintEdgeBar(dst, v, e.score100(), float64(l.b.Dy())/750)
		}
	}
	l.paintDetails(dst)
	return nil
}

func (l *wideLook) paintDetails(dst *image.RGBA) {
	if len(l.parts) == 0 {
		return
	}
	layer := image.NewRGBA(l.b)
	ink := color.NRGBA{255, 255, 255, 255}
	quiet := color.NRGBA{255, 255, 255, 140}
	base := l.partsRect.Max.Y
	size := float64(l.partsTxt.ppem) / 64
	for _, p := range l.parts {
		x := l.partsRect.Min.X + p.x
		switch p.mark {
		case "":
			l.partsTxt.draw(layer, float64(x), float64(base-l.partsTxt.ascent), p.text, ink)
		case "pip":
			h := int(math.Round(size * 1.09))
			y := base - int(math.Round(size*.94))
			paintPill(layer, image.Rect(x, y, x+p.w, y+h), float64(p.w)/2, ink)
		default:
			y := base - int(math.Round(size*.44))
			paintPill(layer, image.Rect(x, y, x+p.w, y+p.w), float64(p.w)/2, quiet)
		}
	}
	area := l.partsRect.Inset(-l.px(14)).Intersect(l.b)
	paintAlphaShadow(dst, layer, area, 3.5*l.k, 2*l.k, .5)
	draw.DrawMask(dst, area, layer, area.Min, image.NewUniform(color.Alpha{212}), image.Point{}, draw.Over)
}

// badgeTone is the badge's own colour for a card: the picked colour lifted to
// a light plate for dark letters or, where that would sink into the art
// behind it, the same colour dark for light letters.
func badgeTone(pick rgbf, behind, saturation float64) (rgbf, bool) {
	hi, lo := pick.maxMin()
	at := func(value float64) rgbf {
		if hi == lo {
			return rgbf{value, value, value}
		}
		s := min(1, .82*saturation*(hi-lo)/hi)
		var out rgbf
		for i := range out {
			out[i] = value * (1 - s*(hi-pick[i])/(hi-lo))
		}
		return out
	}
	contrast := func(a, b float64) float64 { return (max(a, b) + .05) / (min(a, b) + .05) }
	light := at(min(1, max(1.85*hi, hi+.34)))
	dark := contrast(light.luminance(), behind) < 1.38 || behind > .8
	if dark {
		light = at(.45 * hi)
	}
	return light, dark
}

// badgePick is the colour the art itself has behind the badge, and how bright
// the art is there.
func badgePick(art *image.RGBA, badge image.Rectangle) (pick rgbf, behind float64) {
	badge = badge.Intersect(art.Bounds())
	step := max(1, badge.Dy()/16)
	var samples []densitySample
	for y := badge.Min.Y; y < badge.Max.Y; y += step {
		for x := badge.Min.X; x < badge.Max.X; x += step {
			var c rgbf
			n := 0.0
			for yy := y; yy < min(y+step, badge.Max.Y); yy++ {
				i := art.PixOffset(x, yy)
				for range min(step, badge.Max.X-x) {
					c[0] += float64(art.Pix[i])
					c[1] += float64(art.Pix[i+1])
					c[2] += float64(art.Pix[i+2])
					i += 4
					n += 255
				}
			}
			for i := range c {
				c[i] /= n
			}
			behind += c.luminance()
			samples = append(samples, densitySample{c: c, w: 1})
		}
	}
	return densest(samples, .086, .22, .043, 1.55, .63), behind / float64(max(1, len(samples)))
}

// badgeColor is the glass badge's colour and whether its letters are light.
func (l *wideLook) badgeColor(art *artColors) (rgbf, bool) {
	pick, behind := badgePick(l.bare, l.badgeRect)
	saturation := or(l.set.BadgeSaturation, 1)
	hi, lo := pick.maxMin()
	switch {
	case l.set.Shade == "colored" && !l.set.BadgeOwnColor:
		// A tinted card gives its badge the colour of its band.
		pick, _ = art.pair(0, 1)
		saturation *= .9
	case hi < .06 || hi > .5 && (hi-lo)/hi < .13 && (hi-lo)/hi > .04:
		// Black, or a pale wash: the art's colour is elsewhere. Without any the
		// badge is white on black, and stays as pale as the wash.
		if first, _ := art.pair(0, 1); first != neutralArt {
			pick = first
		} else if hi < .06 {
			pick = rgbf{1, 1, 1}
		}
	}
	c, dark := badgeTone(pick, behind, saturation)
	return c, dark || c.luma() < .453
}

// logoBadgeTone reads contrast from the glass and the art showing through it.
// A saturated midtone close to the ink crossover is darkened slightly to
// keep white lettering legible beside the logo.
func logoBadgeTone(c, under rgbf, opacity float64) (rgbf, bool) {
	const inkCrossover = .179
	fill := under.mix(c, opacity)
	hi, lo := fill.maxMin()
	if lightness := fill.luminance(); hi-lo >= .45 && lightness >= inkCrossover && lightness < .25 {
		c = c.mix(rgbf{}, .12)
		fill = under.mix(c, opacity)
	}
	return c, fill.luminance() < inkCrossover
}

func (l *wideLook) paintBadge(dst *image.RGBA, art *artColors) {
	if l.badge == "" {
		return
	}
	r := l.badgeRect
	visible := r.Intersect(dst.Bounds())
	if visible.Empty() {
		return
	}
	h := float64(r.Dy())
	radius := h / 2
	if l.set.BadgeShape == "chip" {
		radius = h * .3
	}
	cover := func(x, y int, inset float64) float64 {
		return boxCoverage(x, y, float64(r.Min.X)+inset, float64(r.Min.Y)+inset, float64(r.Max.X)-inset, float64(r.Max.Y)-inset, max(0, radius-inset))
	}
	k := h / 53
	paintSoftShadow(dst, r, cover, 10.5*k, int(math.Round(6*k)), .5)
	ink := color.NRGBA{255, 255, 255, 236}
	if l.set.BadgeStyle == "" || l.set.BadgeStyle == "glass" {
		c, light := l.badgeColor(art)
		soft := soften(l.bare, r, 20*k)
		opacity := or(l.set.BadgeOpacity, .86)
		if l.set.BadgeByLogo && !l.logoRect.Empty() {
			x := min(max(r.Min.X+r.Dx()/2, visible.Min.X), visible.Max.X-1)
			y := min(max(r.Min.Y+r.Dy()/2, visible.Min.Y), visible.Max.Y-1)
			c, light = logoBadgeTone(c, soft.at(x, y), opacity)
		}
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				if image.Pt(x, y).In(dst.Rect) {
					layPixel(dst, dst.PixOffset(x, y), soft.at(x, y).mix(c, opacity), cover(x, y, 0))
				}
			}
		}
		if !light {
			ink = color.NRGBA{A: 255}
		}
	} else {
		plate := Plate{Style: l.set.BadgeStyle}
		trim, trimmed := plate.trim()
		opacity := or(l.set.BadgeOpacity, .9)
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				if !image.Pt(x, y).In(dst.Rect) {
					continue
				}
				i, a := dst.PixOffset(x, y), cover(x, y, 0)
				if !trimmed {
					layPixel(dst, i, rgbf{10. / 255, 10. / 255, 12. / 255}, a*opacity)
					continue
				}
				layPixel(dst, i, toRGBF(plateSheen((float64(y-r.Min.Y)+.5)/h)), a*opacity)
				layPixel(dst, i, toRGBF(trim).mix(rgbf{}, .1), (a-cover(x, y, 3*k))*.94)
			}
		}
		ink = color.NRGBA{225, 225, 232, 255}
		if trimmed {
			ink = color.NRGBA{255, 255, 255, 255}
		}
	}
	if validHex(l.set.BadgeTextColor) {
		ink = parseHexAccent(l.set.BadgeTextColor)
	}
	x := float64(r.Min.X) + (float64(r.Dx())-l.badgeTxt.width(l.badge))/2
	size := float64(l.badgeTxt.ppem) / 64
	base := float64(r.Min.Y) + math.Round(h/2+size*.42)
	l.badgeTxt.draw(dst, x, base-float64(l.badgeTxt.ascent), l.badge, ink)
}

// solidBounds is the part of a logo that reads as the logo: its faint glow or
// shadow neither makes it smaller nor pushes it off its line. A logo that is
// faint nearly everywhere is all of what shows.
func solidBounds(src image.Image) image.Rectangle {
	img := toRGBA(src)
	b := img.Bounds()
	seen := alphaBounds(img).Add(b.Min)
	out := image.Rectangle{Min: b.Max, Max: b.Min}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		i := img.PixOffset(b.Min.X, y) + 3
		for x := b.Min.X; x < b.Max.X; x++ {
			if img.Pix[i] > 28 {
				out.Min.X, out.Max.X = min(out.Min.X, x), max(out.Max.X, x+1)
				out.Min.Y, out.Max.Y = min(out.Min.Y, y), max(out.Max.Y, y+1)
			}
			i += 4
		}
	}
	if out.Empty() || 4*out.Dx() < seen.Dx() || 4*out.Dy() < seen.Dy() {
		return seen
	}
	return out
}

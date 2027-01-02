package overlays

import (
	"errors"
	"image"
	"image/color"
	"math"
	"slices"
	"strings"
)

// TintLayer picks the poster's own colour. Everything a design tints or
// frosts from the art (shade bands, glass, the sash) shares this pick.
type TintLayer struct {
	// Source "auto" reads the art; "#rrggbb" fixes the colour.
	Source string `json:"source"`
	// Region "bands" reads the art under each shade band; "whole" reads
	// the whole poster.
	Region string `json:"region"`
	// Style "shade" keeps the colour dark enough for light text, "muted"
	// also greys it, "exact" leaves it as picked.
	Style string `json:"style"`
	// Flat uses one colour. Otherwise a poster with two strong colours
	// runs from one to the other across its width.
	Flat bool `json:"flat,omitempty"`
	// Saturation and Lightness scale the "shade" style; 1 is as picked.
	Saturation float64 `json:"saturation"`
	Lightness  float64 `json:"lightness"`
}

func defaultTintLayer() TintLayer {
	return TintLayer{Source: "auto", Region: "bands", Style: "shade", Saturation: 1, Lightness: 1}
}

func normalizeTintLayer(v *TintLayer) {
	d := defaultTintLayer()
	low := func(p *string, fallback string) {
		if *p = strings.ToLower(strings.TrimSpace(*p)); *p == "" {
			*p = fallback
		}
	}
	low(&v.Source, d.Source)
	low(&v.Region, d.Region)
	low(&v.Style, d.Style)
	if v.Saturation == 0 {
		v.Saturation = 1
	}
	if v.Lightness == 0 {
		v.Lightness = 1
	}
}

func validateTintLayer(v *TintLayer) error {
	if (v.Source != "auto" && !validHex(v.Source)) || (v.Region != "bands" && v.Region != "whole") ||
		(v.Style != "shade" && v.Style != "muted" && v.Style != "exact") ||
		!inRange(v.Saturation, .05, 2) || !inRange(v.Lightness, .3, 2) {
		return errors.New("poster tint is out of range")
	}
	return nil
}

// Glass is a frosted plate over softened art.
type Glass struct {
	// Tone "soft" is a pale cast of the poster colour, "vivid" its full
	// strength, "shade" the shade bands' colour with light text.
	Tone string `json:"tone"`
	// Opacity is how much of the plate hides the art.
	Opacity float64 `json:"opacity"`
	// Saturation scales the plate's colour; 1 is the tone's own.
	Saturation *float64 `json:"saturation,omitempty"`
}

func normalizeGlass(g *Glass, opacity float64) *Glass {
	if g == nil {
		return &Glass{Tone: "soft", Opacity: opacity}
	}
	if g.Tone = strings.ToLower(strings.TrimSpace(g.Tone)); g.Tone == "" {
		g.Tone = "soft"
	}
	return g
}

func validateGlass(g *Glass) error {
	if g == nil {
		return nil
	}
	if (g.Tone != "soft" && g.Tone != "vivid" && g.Tone != "shade") || !inRange(g.Opacity, 0, 1) ||
		(g.Saturation != nil && !inRange(*g.Saturation, 0, 2)) {
		return errors.New("glass is out of range")
	}
	return nil
}

func (g *Glass) saturation() float64 {
	if g == nil || g.Saturation == nil {
		return 1
	}
	return *g.Saturation
}

func cloneGlass(g *Glass) *Glass {
	if g == nil {
		return nil
	}
	v := *g
	if g.Saturation != nil {
		s := *g.Saturation
		v.Saturation = &s
	}
	return &v
}

// rgbf is a colour with channels in 0–1, sRGB encoded.
type rgbf [3]float64

func toRGBF(c color.NRGBA) rgbf {
	return rgbf{float64(c.R) / 255, float64(c.G) / 255, float64(c.B) / 255}
}

func (c rgbf) nrgba() color.NRGBA {
	u := func(v float64) uint8 { return uint8(math.Round(min(1, max(0, v)) * 255)) }
	return color.NRGBA{u(c[0]), u(c[1]), u(c[2]), 255}
}

func (c rgbf) mix(d rgbf, t float64) rgbf {
	for i := range c {
		c[i] += (d[i] - c[i]) * t
	}
	return c
}

func (c rgbf) maxMin() (float64, float64) {
	return max(c[0], c[1], c[2]), min(c[0], c[1], c[2])
}

// luma is perceived brightness, straight from the encoded channels.
func (c rgbf) luma() float64 { return .299*c[0] + .587*c[1] + .114*c[2] }

// luminance is WCAG relative luminance.
func (c rgbf) luminance() float64 {
	return .2126*srgbToLinear(c[0]) + .7152*srgbToLinear(c[1]) + .0722*srgbToLinear(c[2])
}

func srgbToLinear(v float64) float64 {
	if v <= .04045 {
		return v / 12.92
	}
	return math.Pow((v+.055)/1.055, 2.4)
}

func linearToSRGB(v float64) float64 {
	if v <= .0031308 {
		return v * 12.92
	}
	return 1.055*math.Pow(v, 1/2.4) - .055
}

// oklab converts to Björn Ottosson's Oklab, whose lightness and hue follow
// the eye far better than HSV's.
func (c rgbf) oklab() [3]float64 {
	r, g, b := srgbToLinear(c[0]), srgbToLinear(c[1]), srgbToLinear(c[2])
	l := math.Cbrt(.4122214708*r + .5363325363*g + .0514459929*b)
	m := math.Cbrt(.2119034982*r + .6806995451*g + .1073969566*b)
	s := math.Cbrt(.0883024619*r + .2817188376*g + .6299787005*b)
	return [3]float64{
		.2104542553*l + .7936177850*m - .0040720468*s,
		1.9779984951*l - 2.4285922050*m + .4505937099*s,
		.0259040371*l + .7827717662*m - .8086757660*s,
	}
}

// fromOklab converts back, easing chroma down until the colour fits sRGB.
func fromOklab(lab [3]float64) rgbf {
	conv := func(k float64) (rgbf, bool) {
		a, b := lab[1]*k, lab[2]*k
		l := math.Pow(lab[0]+.3963377774*a+.2158037573*b, 3)
		m := math.Pow(lab[0]-.1055613458*a-.0638541728*b, 3)
		s := math.Pow(lab[0]-.0894841775*a-1.2914855480*b, 3)
		lin := rgbf{
			4.0767416621*l - 3.3077115913*m + .2309699292*s,
			-1.2684380046*l + 2.6097574011*m - .3413193965*s,
			-.0041960863*l - .7034186147*m + 1.7076147010*s,
		}
		fits := true
		for i, v := range lin {
			if v < -.001 || v > 1.001 {
				fits = false
			}
			lin[i] = linearToSRGB(min(1, max(0, v)))
		}
		return lin, fits
	}
	if c, ok := conv(1); ok {
		return c
	}
	lo, hi := 0.0, 1.0
	for range 12 {
		mid := (lo + hi) / 2
		if _, ok := conv(mid); ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	c, _ := conv(lo)
	return c
}

// artColors is a small copy of the art, taken before any layer paints on
// it, that colours are picked from.
type artColors struct {
	tint TintLayer
	// foot is where the bottom shade band starts, as a share of the height.
	foot float64
	// luma is the art's average brightness.
	luma float64
	px   [artRows][artCols]rgbf
}

const artCols, artRows = 48, 72

// neutralArt stands in for the colour of art that has none.
var neutralArt = rgbf{.18, .31, .47}

func readArtColors(img *image.RGBA, tint *TintLayer) *artColors {
	out := &artColors{tint: defaultTintLayer(), foot: .5}
	if tint != nil {
		out.tint = *tint
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return out
	}
	for r := range artRows {
		y0, y1 := r*h/artRows, max(r*h/artRows+1, (r+1)*h/artRows)
		for c := range artCols {
			x0, x1 := c*w/artCols, max(c*w/artCols+1, (c+1)*w/artCols)
			var sum [3]int
			for y := y0; y < y1; y++ {
				i := img.PixOffset(b.Min.X+x0, b.Min.Y+y)
				for range x1 - x0 {
					sum[0] += int(img.Pix[i])
					sum[1] += int(img.Pix[i+1])
					sum[2] += int(img.Pix[i+2])
					i += 4
				}
			}
			n := float64((y1-y0)*(x1-x0)) * 255
			p := rgbf{float64(sum[0]) / n, float64(sum[1]) / n, float64(sum[2]) / n}
			out.px[r][c] = p
			out.luma += p.luma() / (artRows * artCols)
		}
	}
	return out
}

func angleBetween(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 2*math.Pi)
	return min(d, 2*math.Pi-d)
}

// pair picks the art's leading colour between rows from and to (fractions
// of the height), and a second when another hue is nearly as strong. The
// two come back left to right, as they lie in the art.
//
// Every coloured sample votes for its hue by its area, not its strength, so a
// large soft area beats a small loud one. Skin, sand and wood count for a
// third: they are in nearly every picture and rarely its colour. The colour
// is then the average around the winning hue, weighted to its most colourful
// samples.
func (a *artColors) pair(from, to float64) (rgbf, rgbf) {
	if a.tint.Source != "auto" {
		c := toRGBF(parseHexAccent(a.tint.Source))
		return c, c
	}
	r0 := min(artRows-1, max(0, int(math.Floor(from*artRows))))
	r1 := min(artRows, max(r0+1, int(math.Ceil(to*artRows))))
	type vote struct {
		c                rgbf
		x, hue, amt, own float64
	}
	votes := make([]vote, 0, (r1-r0)*artCols)
	const warmTo, warmChroma, warmShare = math.Pi / 2, .157, .33
	for r := r0; r < r1; r++ {
		for x := range artCols {
			c := a.px[r][x]
			hi, lo := c.maxMin()
			if hi-lo <= .047 || hi <= .087 {
				continue
			}
			chroma := chromaOf(c)
			if chroma <= .013 {
				continue
			}
			v := vote{c: c, x: float64(x), hue: hueOf(c), amt: min(1, hi/.3)}
			if v.hue < warmTo && chroma < warmChroma {
				v.amt *= warmShare
			}
			d := hi - lo
			v.own = v.amt * d * d * d / math.Pow(hi, .79)
			votes = append(votes, v)
		}
	}
	// Too little of the area in colour reads as black and white.
	if len(votes)*100 < (r1-r0)*artCols*6 {
		return neutralArt, neutralArt
	}
	const steps = 72
	const spread, window, apart, clash = .415, .18, .476, 2.
	var fine [steps]float64
	for _, v := range votes {
		fine[int(math.Floor(v.hue/(2*math.Pi)*steps+.5))%steps] += v.amt
	}
	var score [steps]float64
	hueAt := func(i int) float64 { return float64(i) * 2 * math.Pi / steps }
	for d := range steps {
		k := math.Exp(-sq(angleBetween(hueAt(d), 0)) / (2 * spread * spread))
		for i := range steps {
			score[i] += fine[(i+d)%steps] * k
		}
	}
	first, second := 0, -1
	for i, s := range score {
		if s > score[first] {
			first = i
		}
	}
	if !a.tint.Flat {
		// Opposite hues would run into grey between them, so they never pair.
		for i, s := range score {
			if d := angleBetween(hueAt(i), hueAt(first)); d > apart && d < clash && s >= .72*score[first] && (second < 0 || s > score[second]) {
				second = i
			}
		}
	}
	pick := func(i, other int) (rgbf, float64, bool) {
		var sum rgbf
		var x, w float64
		for _, v := range votes {
			d := angleBetween(v.hue, hueAt(i))
			if d >= window || (other >= 0 && d >= angleBetween(v.hue, hueAt(other))) {
				continue
			}
			for c := range sum {
				sum[c] += v.c[c] * v.own
			}
			x += v.x * v.own
			w += v.own
		}
		if w == 0 {
			return neutralArt, 0, false
		}
		for c := range sum {
			sum[c] /= w
		}
		return sum, x / w, true
	}
	c1, x1, ok := pick(first, second)
	if !ok || second < 0 {
		return c1, c1
	}
	c2, x2, ok := pick(second, first)
	// A second hue that is barely a colour beside the first is shadow.
	if !ok || chromaOf(c2) < .65*chromaOf(c1) {
		return c1, c1
	}
	if x2 < x1 {
		c1, c2 = c2, c1
	}
	return c1, c2
}

// hueOf is the colour's HSV hue in radians.
func hueOf(c rgbf) float64 {
	hi, lo := c.maxMin()
	d := hi - lo
	if d == 0 {
		return 0
	}
	var h float64
	switch hi {
	case c[0]:
		h = math.Mod((c[1]-c[2])/d+6, 6)
	case c[1]:
		h = (c[2]-c[0])/d + 2
	default:
		h = (c[0]-c[1])/d + 4
	}
	return h * math.Pi / 3
}

// shades is pair as a shade band paints it.
func (a *artColors) shades(from, to float64) (rgbf, rgbf) {
	if a.tint.Region == "whole" {
		from, to = 0, 1
	}
	l, r := a.pair(from, to)
	return a.shade(l), a.shade(r)
}

// Lightness bounds of a shade: light text reads on the upper one, and below
// the lower one a colour is black.
const shadeDarkest, shadeLightest = .237, .479

// yellowTurn is how far a yellow turns toward orange as it is darkened by
// each step of .05, since a dark yellow is an olive nobody picked.
var yellowTurn = [...]float64{0, .13, .27, .42, .54, .64, .71, .78, .83, .87, .9}

// shade darkens a picked colour until light text reads on it.
func (a *artColors) shade(c rgbf) rgbf {
	lab := c.oklab()
	switch a.tint.Style {
	case "exact":
		return c
	case "muted":
		k := .45
		if chroma := math.Hypot(lab[1], lab[2]); chroma*k > .066 {
			k = .066 / chroma
		}
		lab[0], lab[1], lab[2] = .238+.122*lab[0], lab[1]*k, lab[2]*k
	default:
		// On a poster darker than the colour itself the band would look
		// lit, so it is eased down with the poster.
		ease := 1.0
		if l := c.luma(); l > 0 {
			ease = min(1, .7+.32*a.luma/l)
		}
		light := min(max(lab[0]*ease, shadeDarkest), shadeLightest)
		chroma, hue := math.Hypot(lab[1], lab[2]), math.Atan2(lab[2], lab[1])*180/math.Pi
		if hue > 60 && hue < 125 {
			step := max(0, lab[0]-light) / .05
			i := min(int(step), len(yellowTurn)-2)
			turn := yellowTurn[i] + (yellowTurn[i+1]-yellowTurn[i])*min(1, step-float64(i))
			hue += (60 - hue) * turn * min(1, (125-hue)/14)
		}
		chroma *= a.tint.Saturation * (1 - .44*max(0, lab[0]-shadeLightest))
		lab[0] = light * a.tint.Lightness
		lab[1], lab[2] = chroma*math.Cos(hue*math.Pi/180), chroma*math.Sin(hue*math.Pi/180)
	}
	return fromOklab(lab)
}

// leading picks the poster's one identity colour, for glass and the sash:
// the largest group of near-identical colourful samples. A flat green hill
// beats a sky that drifts through three hues.
func (a *artColors) leading() rgbf {
	if a.tint.Source != "auto" {
		return toRGBF(parseHexAccent(a.tint.Source))
	}
	samples := make([]densitySample, 0, artRows*artCols)
	for r := range a.px {
		// The foot of a poster is mostly shade and lettering, but what shows
		// there is nearest to everything that takes this colour.
		share := math.Exp(-sq(((float64(r)+.5)/artRows-.9)/.9) / 2)
		for _, c := range a.px[r] {
			samples = append(samples, densitySample{c: c, w: share})
		}
	}
	return densest(samples, .03, .38, .064, 1.9, 1.1)
}

// densitySample is a piece of art and how much it counts.
type densitySample struct {
	c   rgbf
	w   float64
	lab [3]float64
}

// densest is the middle of the art's densest group of colours. base is what a
// grey sample counts beside a colourful one; samples darker than dark count
// for less, since near-black reads as fully saturated on a rounding error of
// colour. A group spans reach cells and its colour is the plain average within
// core cells, so the art's own shading of it is kept.
func densest(samples []densitySample, base, dark, cell, reach, core float64) rgbf {
	cells := map[[3]int]float64{}
	for i := range samples {
		s := &samples[i]
		hi, lo := s.c.maxMin()
		s.lab = s.c.oklab()
		count := base
		if hi > 0 {
			count += math.Pow((hi-lo)/hi, .65)
		}
		s.w *= count * sq(min(1, hi/dark))
		cells[[3]int{int(math.Round(s.lab[0] / cell)), int(math.Round(s.lab[1] / cell)), int(math.Round(s.lab[2] / cell))}] += s.w
	}
	var best [3]int
	top := -1.0
	for k, w := range cells {
		if w > top || (w == top && slices.Compare(k[:], best[:]) < 0) {
			best, top = k, w
		}
	}
	centre := [3]float64{float64(best[0]) * cell, float64(best[1]) * cell, float64(best[2]) * cell}
	away := func(s densitySample) float64 {
		return math.Sqrt(sq(s.lab[0]-centre[0]) + sq(s.lab[1]-centre[1]) + sq(s.lab[2]-centre[2]))
	}
	for range 8 {
		var lab [3]float64
		var w float64
		for _, s := range samples {
			if away(s) >= reach*cell {
				continue
			}
			w += s.w
			for i := range lab {
				lab[i] += s.lab[i] * s.w
			}
		}
		if w == 0 {
			break
		}
		for i := range lab {
			centre[i] = lab[i] / w
		}
	}
	var out, all rgbf
	n := 0.0
	for _, s := range samples {
		in := away(s) < core*cell
		if in {
			n++
		}
		for i := range out {
			all[i] += s.c[i] / float64(len(samples))
			if in {
				out[i] += s.c[i]
			}
		}
	}
	if n == 0 {
		return all
	}
	for i := range out {
		out[i] /= n
	}
	return out
}

func chromaOf(c rgbf) float64 {
	lab := c.oklab()
	return math.Hypot(lab[1], lab[2])
}

func sq(v float64) float64 { return v * v }

// glassColor is the plate colour of a glass tone. Dark text sits on "soft"
// and "vivid", so both are light.
func (a *artColors) glassColor(tone string, saturation float64) rgbf {
	c := a.leading()
	hi, lo := c.maxMin()
	sat := 0.0
	if hi > 0 {
		sat = (hi - lo) / hi
	}
	// Art that is nearly grey gives nearly grey glass, not a guessed hue.
	trust := min(1, max(0, (hi-lo-.074)/.055))
	at := func(value, s float64) rgbf {
		s = min(1, s*saturation)
		if hi == lo {
			return rgbf{value, value, value}
		}
		var out rgbf
		for i := range out {
			out[i] = value * (1 - s*(hi-c[i])/(hi-lo))
		}
		return out
	}
	if tone == "vivid" {
		out := at(max(hi, .847), sat*trust)
		// Lighten until black text has a contrast of 7.5 to 1.
		const enough = 7.5*.05 - .05
		if out.luminance() < enough {
			l, h := 0.0, 1.0
			for range 12 {
				if m := (l + h) / 2; out.mix(rgbf{1, 1, 1}, m).luminance() < enough {
					l = m
				} else {
					h = m
				}
			}
			out = out.mix(rgbf{1, 1, 1}, h)
		}
		return out
	}
	return at(.759+.241*hi, min(.55, .66*sat*trust))
}

// usesArtColor reports whether any part takes its colour from the art.
func (l *DesignLayers) usesArtColor() bool {
	poster := func(b *ShadeBand) bool { return b != nil && b.Tint == "poster" }
	return poster(l.TopShade) || poster(l.BottomShade) || (l.Sash != nil && l.Sash.Fill == "poster") ||
		(l.Notch != nil && l.Notch.Style == "frosted") ||
		(l.Info != nil && l.Info.Plate != nil && l.Info.Plate.Style == "frosted")
}

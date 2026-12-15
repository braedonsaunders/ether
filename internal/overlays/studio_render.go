package overlays

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"strings"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// PosterElements carries structured, truthful facts for studio layout placement
// without requiring fragile string parsing of flattened labels.
type PosterElements struct {
	StatusLabels  []string `json:"statusLabels,omitempty"`
	QualityTokens []string `json:"qualityTokens,omitempty"`
	RatingLabels  []string `json:"ratingLabels,omitempty"`
	DetailParts   []string `json:"detailParts,omitempty"` // Year and runtime only; ContentRating is stored separately to prevent duplication.
	PluginLabels  []string `json:"pluginLabels,omitempty"`
	NumericScore  float64  `json:"numericScore,omitempty"`
	ContentRating string   `json:"contentRating,omitempty"`
	Year          int      `json:"year,omitempty"`
}

func (e PosterElements) hasVisualContent(cfg Settings, hasLogo bool) bool {
	if hasLogo && cfg.ArtworkMode == ArtworkModeTextless {
		return true
	}
	if cfg.Vignette == VignetteDark || cfg.Vignette == VignetteTinted {
		return true
	}
	if cfg.Status && cfg.RibbonShape != RibbonShapeOff && e.ribbonLabel(cfg) != "" {
		return true
	}
	if cfg.Quality && cfg.QualityStyle != QualityStyleOff {
		if len(e.QualityTokens) > 0 || (cfg.ShowAgeRating() && (cfg.QualityStyle == QualityStyleAgeOnly || cfg.QualityStyle == QualityStyleQualityAge) && e.ContentRating != "") {
			return true
		}
	}
	if cfg.Ratings && cfg.RatingLayout != RatingLayoutOff && (len(e.RatingLabels) > 0 || e.NumericScore > 0) {
		return true
	}
	if cfg.Details && cfg.RatingLayout != RatingLayoutOff && (len(e.DetailParts) > 0 || e.ContentRating != "") {
		return true
	}
	return false
}

func (e PosterElements) ribbonLabel(cfg Settings) string {
	if len(e.StatusLabels) > 0 {
		return sanitizeLabel(e.StatusLabels[0])
	}
	if (cfg.RibbonTrigger == "" || cfg.RibbonTrigger == "automatic") && len(e.PluginLabels) > 0 {
		return sanitizeLabel(e.PluginLabels[0])
	}
	return ""
}

// bottomDetailParts builds the bottom-line metadata parts (year, runtime, and
// optionally content rating) while guaranteeing content rating is omitted if
// the top corner mark already displays it.
func bottomDetailParts(elements PosterElements, cfg Settings, ageAlreadyShown bool) []string {
	if !cfg.Details {
		return nil
	}
	parts := append([]string{}, elements.DetailParts...)
	if !ageAlreadyShown && cfg.ShowAgeRating() && strings.TrimSpace(elements.ContentRating) != "" {
		parts = append(parts, strings.TrimSpace(elements.ContentRating))
	}
	return parts
}

// canonicalQualityTokens returns verified quality tokens in strict priority
// order: resolution first (never dropped), HDR flavour second, audio third.
func canonicalQualityTokens(tokens []string) []string {
	var res, hdr, audio string
	var other []string
	for _, raw := range tokens {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		upper := strings.ToUpper(tok)
		switch upper {
		case "4K", "1080P", "720P", "SD":
			if res == "" {
				res = tok
			}
		case "DV", "HDR", "HDR10", "HDR10+":
			if hdr == "" {
				hdr = upper
			}
		case "ATMOS", "DTS:X":
			if audio == "" {
				audio = upper
			}
		default:
			other = append(other, tok)
		}
	}
	var out []string
	if res != "" {
		out = append(out, res)
	}
	if hdr != "" {
		out = append(out, hdr)
	}
	if audio != "" {
		out = append(out, audio)
	}
	out = append(out, other...)
	return out
}

type qualityCandidate struct {
	tokens []string
	age    string
}

// qualityDropCandidates returns progressively more compact quality token sets
// following the fixed drop order: Atmos first, then HDR flavour, then age (when
// resolution is present), NEVER dropping resolution.
func qualityDropCandidates(tokens []string, age string) []qualityCandidate {
	canon := canonicalQualityTokens(tokens)
	age = strings.TrimSpace(age)
	if len(canon) == 0 {
		if age != "" {
			return []qualityCandidate{{age: age}}
		}
		return nil
	}
	var out []qualityCandidate
	add := func(toks []string, a string) {
		key := strings.Join(toks, "|") + "#" + a
		for _, prev := range out {
			if strings.Join(prev.tokens, "|")+"#"+prev.age == key {
				return
			}
		}
		cp := append([]string{}, toks...)
		out = append(out, qualityCandidate{tokens: cp, age: a})
	}
	add(canon, age)
	// Step 1: drop audio (Atmos) first.
	noAudio := make([]string, 0, len(canon))
	for _, tok := range canon {
		u := strings.ToUpper(tok)
		if u == "ATMOS" || u == "DTS:X" {
			continue
		}
		noAudio = append(noAudio, tok)
	}
	if len(noAudio) > 0 {
		add(noAudio, age)
	}
	// Step 2: drop HDR flavour second, keeping resolution intact.
	resOnly := make([]string, 0, 1)
	for _, tok := range noAudio {
		u := strings.ToUpper(tok)
		if u == "DV" || u == "HDR" || u == "HDR10" || u == "HDR10+" {
			continue
		}
		resOnly = append(resOnly, tok)
	}
	if len(resOnly) == 0 {
		resOnly = []string{canon[0]}
	}
	add(resOnly, age)
	// Step 3: if age was combined with quality, allow dropping age from top corner
	// (so bottom bar carries it cleanly) while still preserving resolution.
	if age != "" {
		add(resOnly, "")
	}
	return out
}

// topZonePlan holds exact measured bounds for both top-zone elements so they
// are guaranteed never to overlap on any preset or poster width.
type topZonePlan struct {
	ribbonText     string
	ribbonShape    string
	ribbonRect     image.Rectangle
	ribbonFontSize float64

	qualityStyle  string
	qualityTokens []string
	qualityAge    string
	qualityRect   image.Rectangle
	qualityFont   float64
	qualityText   string
	qualityChips  []string
	qualityPadX   int
	showsAge      bool
}

func (s *Service) planTopZone(w, h int, elements PosterElements, cfg Settings, scale float64) (topZonePlan, error) {
	var plan topZonePlan
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(10, sc(18))
	gutter := max(8, sc(10))

	// 1. Measure ribbon (higher visual anchor priority at the top edge).
	ribbonShape := cfg.RibbonShape
	if ribbonShape == "" {
		ribbonShape = RibbonShapePill
	}
	if cfg.Status && ribbonShape != RibbonShapeOff {
		ribbonText := elements.ribbonLabel(cfg)
		if ribbonText != "" {
			plan.ribbonText = ribbonText
			plan.ribbonShape = ribbonShape
			switch ribbonShape {
			case RibbonShapeTop, RibbonShapeBottom:
				ph := max(24, sc(36))
				y := 0
				if ribbonShape == RibbonShapeBottom {
					y = h - ph
				}
				plan.ribbonFontSize = math.Max(10.5, 14*scale)
				plan.ribbonRect = image.Rect(0, y, w, y+ph)
			case RibbonShapeNotch, RibbonShapeBanner:
				fs := math.Max(10.5, 13.5*scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, ribbonText).Ceil()
				face.Close()
				padX := max(12, sc(20))
				nh := max(24, sc(34))
				nw := min(w-2*margin, tw+2*padX)
				x0 := (w - nw) / 2
				plan.ribbonFontSize = fs
				y := 0
				if ribbonShape == RibbonShapeBanner {
					y = margin
				}
				plan.ribbonRect = image.Rect(x0, y, x0+nw, y+nh)
			case RibbonShapeSash:
				fs := math.Max(10, 12*scale)
				plan.ribbonFontSize = fs
				// Diagonal top-left sash occupies the upper-left corner; across the
				// top badge band its outer edge clears ~126*scale horizontally.
				sashClear := min(w/2, max(96, sc(136)))
				plan.ribbonRect = image.Rect(0, 0, sashClear, sashClear)
			default:
				fs := math.Max(10.5, 13*scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, ribbonText).Ceil()
				face.Close()
				padX := max(10, sc(14))
				ph := max(24, sc(32))
				pw := min(w-2*margin, tw+2*padX)
				plan.ribbonFontSize = fs
				plan.ribbonRect = image.Rect(margin, margin, margin+pw, margin+ph)
			}
		}
	}

	// 2. Measure quality & age mark and enforce collision-free placement.
	qStyle := cfg.QualityStyle
	if qStyle == "" || qStyle == QualityStylePills {
		qStyle = QualityStyleEdgePill
	}
	if !cfg.Quality || qStyle == QualityStyleOff {
		return plan, nil
	}
	tokens := canonicalQualityTokens(elements.QualityTokens)
	age := ""
	if cfg.ShowAgeRating() && (qStyle == QualityStyleQualityAge || qStyle == QualityStyleAgeOnly) {
		age = strings.TrimSpace(elements.ContentRating)
	}
	if qStyle == QualityStyleAgeOnly {
		tokens = nil
	}
	if len(tokens) == 0 && age == "" {
		return plan, nil
	}

	ribbonRect := plan.ribbonRect
	if plan.ribbonShape == RibbonShapeBottom {
		ribbonRect = image.Rectangle{}
	}
	availFullW := w - 2*margin
	availBesideW := availFullW
	if !ribbonRect.Empty() {
		availBesideW = (w - margin) - (ribbonRect.Max.X + gutter)
	}

	// Bookmark hangs flush from y=0 at top-right; check clearance beside ribbon
	// and measure each line against bookmark width before dropping optional tokens.
	if qStyle == QualityStyleBookmark {
		bw := max(52, sc(74))
		maxLineW := bw - max(6, sc(8))
		cands := qualityDropCandidates(tokens, "")
		for _, cand := range cands {
			allFit := true
			for i, tok := range cand.tokens {
				fs := bookmarkLineFontSize(i, scale)
				face, err := s.renderFace(fs)
				if err != nil {
					return plan, err
				}
				tw := font.MeasureString(face, tok).Ceil()
				face.Close()
				if tw > maxLineW {
					allFit = false
					break
				}
			}
			if !allFit && len(cand.tokens) > 1 {
				continue
			}
			bh := bookmarkHeight(len(cand.tokens), scale)
			bmRect := image.Rect(w-margin-bw, 0, w-margin, bh)
			if ribbonRect.Empty() || !bmRect.Overlaps(ribbonRect.Inset(-gutter)) {
				plan.qualityStyle = QualityStyleBookmark
				plan.qualityTokens = cand.tokens
				plan.qualityRect = bmRect
				return plan, nil
			}
			break
		}
		if len(cands) > 0 {
			// If a very wide centered notch touches the top-right bookmark, fall
			// through to a clean right-aligned pill placed below the notch so all
			// quality facts remain visible with zero overlap.
			qStyle = QualityStyleEdgePill
		}
	}

	// Pill / icon-row placement solver:
	// Pass A: try full facts beside the ribbon at y=margin (1.0x then 0.88x).
	// Pass B: for a centered top notch, move cleanly below the notch BEFORE
	//         dropping any quality fact (full width available, zero overlap!).
	// Pass C: drop optional tokens in fixed order (Atmos -> HDR -> age, NEVER
	//         resolution) until it fits cleanly without overlapping ribbonRect.
	tryMeasure := func(style string, cand qualityCandidate, fontScale float64, maxW int) (width, height, padX int, fs float64, text string, chips []string, ok bool, err error) {
		switch style {
		case QualityStyleIconRow:
			if len(cand.tokens) == 0 {
				return 0, 0, 0, 0, "", nil, false, nil
			}
			fs = math.Max(9.5, 12*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			gap := max(4, sc(6*fontScale))
			padX = max(7, sc(10*fontScale))
			height = max(21, sc(28*fontScale))
			totalW := 0
			for i, tok := range cand.tokens {
				cw := font.MeasureString(face, tok).Ceil() + 2*padX
				if i > 0 {
					totalW += gap
				}
				totalW += cw
			}
			if totalW <= maxW {
				return totalW, height, padX, fs, "", cand.tokens, true, nil
			}
			return totalW, height, padX, fs, "", cand.tokens, false, nil
		default:
			parts := append([]string{}, cand.tokens...)
			if cand.age != "" {
				parts = append(parts, cand.age)
			}
			if len(parts) == 0 {
				return 0, 0, 0, 0, "", nil, false, nil
			}
			text = strings.Join(parts, " · ")
			fs = math.Max(9.5, 12.5*scale*fontScale)
			face, ferr := s.renderFace(fs)
			if ferr != nil {
				return 0, 0, 0, 0, "", nil, false, ferr
			}
			defer face.Close()
			padX = max(8, sc(12*fontScale))
			height = max(22, sc(30*fontScale))
			width = font.MeasureString(face, text).Ceil() + 2*padX
			return width, height, padX, fs, text, nil, width <= maxW, nil
		}
	}

	cands := qualityDropCandidates(tokens, age)
	if len(cands) == 0 {
		return plan, nil
	}

	// Pass A: Full facts beside ribbon at top y=margin.
	if availBesideW > 0 {
		for _, fScale := range []float64{1.0, 0.88} {
			pw, ph, padX, fs, text, chips, fits, err := tryMeasure(qStyle, cands[0], fScale, availBesideW)
			if err != nil {
				return plan, err
			}
			if fits {
				qRect := image.Rect(w-margin-pw, margin, w-margin, margin+ph)
				if ribbonRect.Empty() || !qRect.Overlaps(ribbonRect) {
					plan.qualityStyle = qStyle
					plan.qualityTokens = cands[0].tokens
					plan.qualityAge = cands[0].age
					plan.qualityRect = qRect
					plan.qualityFont = fs
					plan.qualityText = text
					plan.qualityChips = chips
					plan.qualityPadX = padX
					plan.showsAge = cands[0].age != ""
					return plan, nil
				}
			}
		}
	}

	// Pass B: If top ribbon is a centered notch, move the quality mark cleanly
	// below the notch band so full facts stay intact with zero overlap.
	if plan.ribbonShape == RibbonShapeNotch && !ribbonRect.Empty() {
		yBelow := ribbonRect.Max.Y + gutter
		for _, cand := range cands {
			for _, fScale := range []float64{1.0, 0.88} {
				pw, ph, padX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, fScale, availFullW)
				if err != nil {
					return plan, err
				}
				if fits {
					plan.qualityStyle = qStyle
					plan.qualityTokens = cand.tokens
					plan.qualityAge = cand.age
					plan.qualityRect = image.Rect(w-margin-pw, yBelow, w-margin, yBelow+ph)
					plan.qualityFont = fs
					plan.qualityText = text
					plan.qualityChips = chips
					plan.qualityPadX = padX
					plan.showsAge = cand.age != ""
					return plan, nil
				}
			}
		}
	}

	// Pass C: Drop optional tokens in fixed order (Atmos -> HDR -> age, never resolution)
	// beside the ribbon; if still tight, place below the ribbon band.
	for _, cand := range cands {
		if availBesideW > 0 {
			for _, fScale := range []float64{1.0, 0.88} {
				pw, ph, padX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, fScale, availBesideW)
				if err != nil {
					return plan, err
				}
				if fits {
					qRect := image.Rect(w-margin-pw, margin, w-margin, margin+ph)
					if ribbonRect.Empty() || !qRect.Overlaps(ribbonRect) {
						plan.qualityStyle = qStyle
						plan.qualityTokens = cand.tokens
						plan.qualityAge = cand.age
						plan.qualityRect = qRect
						plan.qualityFont = fs
						plan.qualityText = text
						plan.qualityChips = chips
						plan.qualityPadX = padX
						plan.showsAge = cand.age != ""
						return plan, nil
					}
				}
			}
		}
	}

	// Final guaranteed non-overlapping fallback below the ribbon band.
	yBelow := margin
	if !ribbonRect.Empty() {
		yBelow = ribbonRect.Max.Y + gutter
	}
	for _, cand := range cands {
		pw, ph, padX, fs, text, chips, fits, err := tryMeasure(qStyle, cand, 0.85, availFullW)
		if err != nil {
			return plan, err
		}
		if fits || cand.age == "" {
			pw = min(pw, availFullW)
			plan.qualityStyle = qStyle
			plan.qualityTokens = cand.tokens
			plan.qualityAge = cand.age
			plan.qualityRect = image.Rect(w-margin-pw, yBelow, w-margin, yBelow+ph)
			plan.qualityFont = fs
			plan.qualityText = text
			plan.qualityChips = chips
			plan.qualityPadX = padX
			plan.showsAge = cand.age != ""
			return plan, nil
		}
	}
	return plan, nil
}

func bookmarkLineFontSize(lineIdx int, scale float64) float64 {
	switch lineIdx {
	case 0:
		return math.Max(10, 14*scale)
	case 1:
		return math.Max(9, 11*scale)
	default:
		return math.Max(8.5, 9.5*scale)
	}
}

func bookmarkHeight(lines int, scale float64) int {
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	switch {
	case lines >= 3:
		return max(58, sc(78))
	case lines == 2:
		return max(48, sc(64))
	default:
		return max(40, sc(50))
	}
}

// samplePosterColor inspects a bounded 16x24 grid across the poster to derive a
// deep artwork-tinted base color and a legible highlight accent in under 0.2ms.
func samplePosterColor(img image.Image) (tint color.NRGBA, accent color.NRGBA) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return color.NRGBA{R: 12, G: 18, B: 28, A: 255}, color.NRGBA{R: 212, G: 165, B: 116, A: 255}
	}
	const cols, rows = 16, 24
	var sumR, sumG, sumB float64
	var bestSat float64 = -1
	bestR, bestG, bestB := uint8(212), uint8(165), uint8(116)
	count := 0
	for ry := 0; ry < rows; ry++ {
		y := b.Min.Y + (ry*h)/rows
		for rx := 0; rx < cols; rx++ {
			x := b.Min.X + (rx*w)/cols
			r16, g16, b16, _ := img.At(x, y).RGBA()
			r, g, bl := float64(r16>>8), float64(g16>>8), float64(b16>>8)
			sumR += r
			sumG += g
			sumB += bl
			count++

			maxC := math.Max(r, math.Max(g, bl))
			minC := math.Min(r, math.Min(g, bl))
			lum := (maxC + minC) / 510.0
			sat := 0.0
			if maxC > 0 {
				sat = (maxC - minC) / maxC
			}
			// Prefer moderately bright, saturated tones for artwork-matched accents.
			score := sat * (1.0 - math.Abs(lum-0.55))
			if score > bestSat && maxC > 70 {
				bestSat = score
				bestR, bestG, bestB = uint8(r), uint8(g), uint8(bl)
			}
		}
	}
	if count == 0 {
		return color.NRGBA{R: 12, G: 18, B: 28, A: 255}, color.NRGBA{R: 212, G: 165, B: 116, A: 255}
	}
	// Deepen the average hue so frosted surfaces and vignettes stay readable.
	avgR := uint8(math.Min(48, (sumR/float64(count))*0.26))
	avgG := uint8(math.Min(48, (sumG/float64(count))*0.26))
	avgB := uint8(math.Min(56, (sumB/float64(count))*0.28))
	return color.NRGBA{R: avgR, G: avgG, B: avgB, A: 255}, color.NRGBA{R: bestR, G: bestG, B: bestB, A: 255}
}

func parseHexAccent(hexStr string) color.NRGBA {
	if len(hexStr) == 7 && hexStr[0] == '#' {
		if raw, err := hex.DecodeString(hexStr[1:]); err == nil && len(raw) == 3 {
			return color.NRGBA{R: raw[0], G: raw[1], B: raw[2], A: 255}
		}
	}
	return color.NRGBA{R: 212, G: 165, B: 116, A: 255}
}

func scoreTierColor(score float64, palette string, sampledAccent, customAccent color.NRGBA) color.NRGBA {
	switch palette {
	case RatingPalettePoster:
		return sampledAccent
	case RatingPaletteAccent:
		return customAccent
	default:
		switch {
		case score >= 8.0:
			return color.NRGBA{R: 234, G: 179, B: 8, A: 255} // Gold
		case score >= 6.5:
			return color.NRGBA{R: 203, G: 213, B: 225, A: 255} // Silver
		default:
			return color.NRGBA{R: 217, G: 119, B: 6, A: 255} // Bronze
		}
	}
}

func (s *Service) paintStudio(ctx context.Context, dst *image.RGBA, elements PosterElements, _ []string, logoBytes []byte, cfg Settings) error {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	scale := float64(w) / 500.0
	if w > h {
		// Landscape 16:9 card scales relative to height so overlays match portrait density.
		scale = float64(h) / 540.0
	}
	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }

	tint, posterAccent := samplePosterColor(dst)
	customAccent := parseHexAccent(cfg.Accent)
	scoreColor := scoreTierColor(elements.NumericScore, cfg.RatingPalette, posterAccent, customAccent)

	var layers []studioLayer
	if cfg.Vignette == VignetteTinted || cfg.Vignette == VignetteDark {
		base := color.NRGBA{R: 9, G: 13, B: 20, A: 255}
		if cfg.Vignette == VignetteTinted {
			base = tint
		}
		layers = append(layers, studioLayer{"vignette", func(target *image.RGBA) error {
			paintStudioVignette(target, base)
			return nil
		}})
	}

	// 2. Plan collision-free top zone (ribbon + quality/age) BEFORE painting.
	topPlan, err := s.planTopZone(w, h, elements, cfg, scale)
	if err != nil {
		return err
	}

	// 3. Clearlogo overlay (when textless mode is enabled and logo bytes exist)
	bottomReserve := sc(28)
	if (cfg.Ratings || cfg.Details) && cfg.RatingLayout != RatingLayoutOff && (len(elements.RatingLabels) > 0 || elements.NumericScore > 0 || len(elements.DetailParts) > 0 || elements.ContentRating != "") {
		switch cfg.RatingLayout {
		case RatingLayoutFrostedBar, RatingLayoutScoreBar:
			bottomReserve = sc(86)
		case RatingLayoutMinimalist, RatingLayoutClean:
			bottomReserve = sc(62)
		default:
			bottomReserve = sc(70)
		}
	}
	bottomStrip := topPlan.ribbonShape == RibbonShapeBottom
	if bottomStrip {
		bottomReserve += topPlan.ribbonRect.Dy()
	}
	if cfg.ArtworkMode == ArtworkModeTextless && len(logoBytes) > 0 {
		layers = append(layers, studioLayer{"logo", func(target *image.RGBA) error {
			paintClearlogo(target, logoBytes, cfg.LogoSize, bottomReserve, scale)
			return nil
		}})
	}
	if topPlan.ribbonText != "" {
		layers = append(layers, studioLayer{"ribbon", func(target *image.RGBA) error {
			return s.paintPlannedRibbon(target, topPlan, cfg, tint, posterAccent, customAccent, scale)
		}})
	}
	showsAge := topPlan.showsAge
	if cfg.Canvas != nil {
		if cfg.Canvas.Objects["marks"].Hidden {
			showsAge = false
		}
		if cfg.ShowAgeRating() && cfg.Canvas.Objects["age"].Scale > 0 {
			ageCfg := cfg
			ageCfg.Status, ageCfg.Quality, ageCfg.QualityStyle = false, true, QualityStyleAgeOnly
			agePlan, err := s.planTopZone(w, h, elements, ageCfg, scale)
			if err != nil {
				return err
			}
			if !agePlan.qualityRect.Empty() {
				if !topPlan.qualityRect.Empty() {
					agePlan.qualityRect = agePlan.qualityRect.Add(image.Pt(0, topPlan.qualityRect.Max.Y))
				}
				layers = append(layers, studioLayer{"age", func(target *image.RGBA) error {
					return s.paintPlannedQuality(target, agePlan, cfg, tint, scoreColor, posterAccent, customAccent, scale)
				}})
				showsAge = showsAge || !cfg.Canvas.Objects["age"].Hidden
			}
			if strings.TrimSpace(cfg.QualityStyle) == QualityStyleQualityAge && !cfg.Canvas.Objects["age"].Hidden {
				marksCfg := cfg
				marksCfg.QualityStyle = QualityStyleEdgePill
				topPlan, err = s.planTopZone(w, h, elements, marksCfg, scale)
				if err != nil {
					return err
				}
			}
		}
	}
	if !topPlan.qualityRect.Empty() {
		layers = append(layers, studioLayer{"marks", func(target *image.RGBA) error {
			return s.paintPlannedQuality(target, topPlan, cfg, tint, scoreColor, posterAccent, customAccent, scale)
		}})
	}
	if (cfg.Ratings || cfg.Details) && cfg.RatingLayout != RatingLayoutOff {
		layers = append(layers, studioLayer{"ratings", func(target *image.RGBA) error {
			if bottomStrip {
				target = target.SubImage(image.Rect(0, 0, w, topPlan.ribbonRect.Min.Y)).(*image.RGBA)
			}
			switch cfg.RatingLayout {
			case RatingLayoutFrostedBar:
				return s.paintFrostedBar(target, elements, cfg, tint, scoreColor, showsAge, scale)
			case RatingLayoutScoreBar:
				return s.paintScoreBar(target, elements, cfg, tint, scoreColor, showsAge, scale)
			case RatingLayoutMinimalist:
				return s.paintMinimalistRating(target, elements, cfg, scoreColor, showsAge, scale)
			case RatingLayoutClean:
				return s.paintCleanRating(target, elements, cfg, scoreColor, showsAge, scale)
			default:
				return s.paintStudioPills(target, elements, cfg, tint, scoreColor, customAccent, showsAge, scale)
			}
		}})
	}
	if cfg.Canvas != nil {
		if cfg.Canvas.Shape != "" {
			layers = append(layers, studioLayer{"shape", func(target *image.RGBA) error {
				rect := image.Rect(w*2/5, h*2/5, w*3/5, h*2/5+w/5)
				radius := 0
				if cfg.Canvas.Shape == "ellipse" {
					radius = rect.Dx() / 2
				}
				fill := customAccent
				fill.A = 225
				rounded(target, rect, radius, fill)
				return nil
			}})
		}
		if sanitizeLabel(cfg.Canvas.Text) != "" {
			layers = append(layers, studioLayer{"text", func(target *image.RGBA) error {
				return s.paintPosterText(target, cfg.Canvas.Text, customAccent, scale)
			}})
		}
	}
	return paintStudioLayers(ctx, dst, cfg.Canvas, layers)
}

func paintStudioVignette(dst *image.RGBA, base color.NRGBA) {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	bottomH := int(float64(h) * 0.46)
	for offset := 0; offset < bottomH; offset++ {
		y := h - 1 - offset
		t := 1.0 - float64(offset)/float64(bottomH)
		// Smooth quadratic ease so the gradient never forms a hard shelf line.
		alpha := uint8(math.Round(228 * t * t))
		c := color.NRGBA{R: base.R, G: base.G, B: base.B, A: alpha}
		draw.Draw(dst, image.Rect(0, y, w, y+1), image.NewUniform(c), image.Point{}, draw.Over)
	}
	topH := int(float64(h) * 0.20)
	for offset := 0; offset < topH; offset++ {
		t := 1.0 - float64(offset)/float64(topH)
		alpha := uint8(math.Round(135 * t * t))
		c := color.NRGBA{R: base.R, G: base.G, B: base.B, A: alpha}
		draw.Draw(dst, image.Rect(0, offset, w, offset+1), image.NewUniform(c), image.Point{}, draw.Over)
	}
}

func paintClearlogo(dst *image.RGBA, logoBytes []byte, sizeMode string, bottomReserve int, scale float64) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(logoBytes))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 20_000_000 {
		return
	}
	logoImg, _, err := image.Decode(bytes.NewReader(logoBytes))
	if err != nil {
		return
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	maxWFrac, maxHFrac := 0.72, 0.20
	switch sizeMode {
	case "small":
		maxWFrac, maxHFrac = 0.56, 0.15
	case "large":
		maxWFrac, maxHFrac = 0.84, 0.25
	}
	maxW := int(float64(w) * maxWFrac)
	maxH := int(float64(h) * maxHFrac)
	if maxW <= 0 || maxH <= 0 {
		return
	}
	ratio := math.Min(float64(maxW)/float64(cfg.Width), float64(maxH)/float64(cfg.Height))
	tw := max(1, int(math.Round(float64(cfg.Width)*ratio)))
	th := max(1, int(math.Round(float64(cfg.Height)*ratio)))

	scaled := image.NewRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), logoImg, logoImg.Bounds(), draw.Src, nil)

	x := (w - tw) / 2
	y := h - bottomReserve - th - max(8, int(math.Round(12*scale)))
	if y < int(float64(h)*0.42) {
		y = int(float64(h) * 0.42)
	}

	// Soft drop shadow from logo alpha channel so white logos read on bright frames.
	shadowOffset := max(2, int(math.Round(3*scale)))
	shadowMask := image.NewAlpha(image.Rect(0, 0, tw, th))
	for sy := 0; sy < th; sy++ {
		for sx := 0; sx < tw; sx++ {
			a := scaled.RGBAAt(sx, sy).A
			if a > 0 {
				shadowMask.SetAlpha(sx, sy, color.Alpha{A: uint8(uint16(a) * 165 / 255)})
			}
		}
	}
	shadowRect := image.Rect(x, y+shadowOffset, x+tw, y+shadowOffset+th)
	draw.DrawMask(dst, shadowRect, image.NewUniform(color.NRGBA{R: 0, G: 0, B: 0, A: 255}), image.Point{}, shadowMask, image.Point{}, draw.Over)
	draw.Draw(dst, image.Rect(x, y, x+tw, y+th), scaled, image.Point{}, draw.Over)
}

func (s *Service) paintPlannedRibbon(dst *image.RGBA, plan topZonePlan, cfg Settings, tint, posterAccent, customAccent color.NRGBA, scale float64) error {
	fill := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 205}
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	if cfg.RibbonFinish == RibbonFinishFilled {
		fill = posterAccent
		if cfg.RatingPalette == RatingPaletteAccent || cfg.Style == "solid" {
			fill = customAccent
		}
		fill.A = 242
		ink = readableInk(fill)
	}

	if strings.HasPrefix(cfg.RibbonColor, "#") {
		fill = parseHexAccent(cfg.RibbonColor)
		fill.A = 205
		if cfg.RibbonFinish == RibbonFinishFilled {
			fill.A = 242
		}
		ink = readableInk(fill)
	}

	face, err := s.renderFace(plan.ribbonFontSize)
	if err != nil {
		return err
	}
	defer face.Close()

	switch plan.ribbonShape {
	case RibbonShapeTop, RibbonShapeBottom:
		draw.Draw(dst, plan.ribbonRect, image.NewUniform(fill), image.Point{}, draw.Over)
		drawCenteredText(dst, face, fitStudioLabel(face, plan.ribbonText, plan.ribbonRect.Dx()-12), plan.ribbonRect, ink)
	case RibbonShapeNotch, RibbonShapeBanner:
		drawTopNotch(dst, plan.ribbonRect, max(8, int(math.Round(10*scale))), fill, color.NRGBA{R: 255, G: 255, B: 255, A: 65})
		drawCenteredText(dst, face, fitStudioLabel(face, plan.ribbonText, plan.ribbonRect.Dx()-16), plan.ribbonRect, ink)
	case RibbonShapeSash:
		paintDiagonalSash(dst, face, plan.ribbonText, fill, ink, scale)
	default:
		border := color.NRGBA{R: 255, G: 255, B: 255, A: 68}
		if cfg.RibbonFinish == RibbonFinishFilled {
			border = fill
		}
		rounded(dst, plan.ribbonRect, max(7, int(math.Round(9*scale))), border)
		rounded(dst, plan.ribbonRect.Inset(1), max(6, int(math.Round(8*scale))), fill)
		drawCenteredText(dst, face, fitStudioLabel(face, plan.ribbonText, plan.ribbonRect.Dx()-16), plan.ribbonRect, ink)
	}
	return nil
}

func drawTopNotch(dst *image.RGBA, rect image.Rectangle, radius int, fill, border color.NRGBA) {
	mask := image.NewAlpha(rect)
	taper := max(4, radius/2)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		frac := float64(y-rect.Min.Y) / math.Max(1, float64(rect.Dy()))
		inset := int(math.Round(frac * float64(taper)))
		left := rect.Min.X + inset
		right := rect.Max.X - inset
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if x < left || x >= right {
				continue
			}
			cov := 1.0
			if y >= rect.Max.Y-radius {
				cx := max(left+radius, min(x, right-radius-1))
				cy := rect.Max.Y - radius - 1
				dist := math.Hypot(float64(x-cx), float64(y-cy))
				cov = math.Max(0, math.Min(1, float64(radius)+0.5-dist))
			}
			mask.SetAlpha(x, y, color.Alpha{A: uint8(255 * cov)})
		}
	}
	draw.DrawMask(dst, rect, image.NewUniform(border), image.Point{}, mask, rect.Min, draw.Over)
	inner := image.Rect(rect.Min.X+1, rect.Min.Y, rect.Max.X-1, rect.Max.Y-1)
	if inner.Dx() > 2 && inner.Dy() > 2 {
		innerMask := image.NewAlpha(inner)
		for y := inner.Min.Y; y < inner.Max.Y; y++ {
			frac := float64(y-inner.Min.Y) / math.Max(1, float64(inner.Dy()))
			inset := int(math.Round(frac * float64(taper)))
			left := inner.Min.X + inset
			right := inner.Max.X - inset
			for x := inner.Min.X; x < inner.Max.X; x++ {
				if x < left || x >= right {
					continue
				}
				cov := 1.0
				if y >= inner.Max.Y-max(1, radius-1) {
					r := max(1, radius-1)
					cx := max(left+r, min(x, right-r-1))
					cy := inner.Max.Y - r - 1
					dist := math.Hypot(float64(x-cx), float64(y-cy))
					cov = math.Max(0, math.Min(1, float64(r)+0.5-dist))
				}
				innerMask.SetAlpha(x, y, color.Alpha{A: uint8(255 * cov)})
			}
		}
		draw.DrawMask(dst, inner, image.NewUniform(fill), image.Point{}, innerMask, inner.Min, draw.Over)
	}
}

// paintDiagonalSash renders a crisp 45-degree corner ribbon in pure Go by
// drawing the horizontal strip first and bilinear-rotating onto top-left dst.
func paintDiagonalSash(dst *image.RGBA, face font.Face, label string, fill, ink color.NRGBA, scale float64) {
	stripW := max(150, int(math.Round(240*scale)))
	stripH := max(24, int(math.Round(34*scale)))
	strip := image.NewRGBA(image.Rect(0, 0, stripW, stripH))
	draw.Draw(strip, strip.Bounds(), image.NewUniform(fill), image.Point{}, draw.Src)
	border := color.NRGBA{R: 255, G: 255, B: 255, A: 72}
	draw.Draw(strip, image.Rect(0, 0, stripW, 1), image.NewUniform(border), image.Point{}, draw.Over)
	draw.Draw(strip, image.Rect(0, stripH-1, stripW, stripH), image.NewUniform(border), image.Point{}, draw.Over)
	drawCenteredText(strip, face, fitStudioLabel(face, label, int(float64(max(44, int(math.Round(60*scale))))*1.414)-8), strip.Bounds(), ink)

	cx := float64(max(44, int(math.Round(60*scale))))
	cy := cx
	const invSqrt2 = 0.7071067811865476
	halfW := float64(stripW) / 2.0
	halfH := float64(stripH) / 2.0
	limit := min(dst.Bounds().Dx(), min(dst.Bounds().Dy(), max(120, int(math.Round(195*scale)))))

	for dy := 0; dy < limit; dy++ {
		for dx := 0; dx < limit; dx++ {
			rx := float64(dx) - cx
			ry := float64(dy) - cy
			sx := (rx-ry)*invSqrt2 + halfW
			sy := (rx+ry)*invSqrt2 + halfH
			if sx < 0 || sx >= float64(stripW-1) || sy < 0 || sy >= float64(stripH-1) {
				continue
			}
			srcColor := sampleBilinear(strip, sx, sy)
			if srcColor.A == 0 {
				continue
			}
			blendOver(dst, dx, dy, srcColor)
		}
	}
}

func fitStudioLabel(face font.Face, label string, maxWidth int) string {
	if font.MeasureString(face, label).Ceil() <= maxWidth {
		return label
	}
	chars := []rune(label)
	for len(chars) > 0 {
		chars = chars[:len(chars)-1]
		candidate := string(chars) + "…"
		if font.MeasureString(face, candidate).Ceil() <= maxWidth {
			return candidate
		}
	}
	return ""
}

func sampleBilinear(src *image.RGBA, x, y float64) color.NRGBA {
	x0, y0 := int(x), int(y)
	fx, fy := x-float64(x0), y-float64(y0)
	c00 := src.RGBAAt(x0, y0)
	c10 := src.RGBAAt(x0+1, y0)
	c01 := src.RGBAAt(x0, y0+1)
	c11 := src.RGBAAt(x0+1, y0+1)
	lerp := func(a, b, c, d uint8) uint8 {
		top := float64(a)*(1-fx) + float64(b)*fx
		bot := float64(c)*(1-fx) + float64(d)*fx
		return uint8(math.Round(top*(1-fy) + bot*fy))
	}
	a := lerp(c00.A, c10.A, c01.A, c11.A)
	if a == 0 {
		return color.NRGBA{}
	}
	pr := lerp(c00.R, c10.R, c01.R, c11.R)
	pg := lerp(c00.G, c10.G, c01.G, c11.G)
	pb := lerp(c00.B, c10.B, c01.B, c11.B)
	return color.NRGBA{
		R: uint8(min(255, int(pr)*255/int(a))),
		G: uint8(min(255, int(pg)*255/int(a))),
		B: uint8(min(255, int(pb)*255/int(a))),
		A: a,
	}
}

func blendOver(dst *image.RGBA, x, y int, src color.NRGBA) {
	if src.A == 0 {
		return
	}
	if src.A == 255 {
		dst.SetRGBA(x, y, color.RGBA{R: src.R, G: src.G, B: src.B, A: 255})
		return
	}
	dst.Set(x, y, compositePixel(dst.RGBAAt(x, y), src))
}

func compositePixel(bg color.RGBA, src color.NRGBA) color.RGBA {
	sa := float64(src.A) / 255
	inv := 1 - sa
	return color.RGBA{
		R: uint8(math.Round(float64(src.R)*sa + float64(bg.R)*inv)),
		G: uint8(math.Round(float64(src.G)*sa + float64(bg.G)*inv)),
		B: uint8(math.Round(float64(src.B)*sa + float64(bg.B)*inv)),
		A: uint8(math.Round(float64(src.A) + float64(bg.A)*inv)),
	}
}

func (s *Service) paintPlannedQuality(dst *image.RGBA, plan topZonePlan, cfg Settings, tint, scoreColor, posterAccent, customAccent color.NRGBA, scale float64) error {
	bg := color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 215}
	border := color.NRGBA{R: 255, G: 255, B: 255, A: 68}
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	if cfg.Style == "solid" && cfg.RatingLayout == RatingLayoutPills {
		bg = customAccent
		bg.A = 242
		border = bg
		ink = readableInk(bg)
	}

	switch plan.qualityStyle {
	case QualityStyleBookmark:
		rect := plan.qualityRect
		notchDepth := max(8, int(math.Round(12*scale)))
		drawBookmark(dst, rect, notchDepth, bg, border)
		usableH := rect.Dy() - notchDepth - max(4, int(math.Round(6*scale)))
		topY := rect.Min.Y + max(4, int(math.Round(5*scale)))
		lines := plan.qualityTokens
		if len(lines) == 0 {
			return nil
		}
		lineH := usableH / len(lines)
		for i, tok := range lines {
			fs := bookmarkLineFontSize(i, scale)
			var c color.NRGBA
			switch i {
			case 0:
				c = ink
			case 1:
				c = scoreColor
			default:
				c = color.NRGBA{R: 226, G: 232, B: 240, A: 240}
			}
			face, err := s.renderFace(fs)
			if err != nil {
				return err
			}
			band := image.Rect(rect.Min.X, topY+i*lineH, rect.Max.X, topY+(i+1)*lineH)
			drawCenteredText(dst, face, tok, band, c)
			face.Close()
		}
	case QualityStyleIconRow:
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		gap := max(4, int(math.Round(6*scale)))
		rightX := plan.qualityRect.Max.X
		for i := len(plan.qualityChips) - 1; i >= 0; i-- {
			tok := plan.qualityChips[i]
			cw := font.MeasureString(face, tok).Ceil() + 2*plan.qualityPadX
			r := image.Rect(rightX-cw, plan.qualityRect.Min.Y, rightX, plan.qualityRect.Max.Y)
			rounded(dst, r, max(5, int(math.Round(7*scale))), border)
			rounded(dst, r.Inset(1), max(4, int(math.Round(6*scale))), bg)
			drawCenteredText(dst, face, tok, r, ink)
			rightX -= cw + gap
		}
	default:
		if plan.qualityStyle == QualityStyleQualityAge && !(cfg.Style == "solid" && cfg.RatingLayout == RatingLayoutPills) {
			border = posterAccent
			border.A = 200
		}
		face, err := s.renderFace(plan.qualityFont)
		if err != nil {
			return err
		}
		defer face.Close()
		rounded(dst, plan.qualityRect, max(6, int(math.Round(8*scale))), border)
		rounded(dst, plan.qualityRect.Inset(1), max(5, int(math.Round(7*scale))), bg)
		drawCenteredText(dst, face, plan.qualityText, plan.qualityRect, ink)
	}
	return nil
}

func drawBookmark(dst *image.RGBA, rect image.Rectangle, notchDepth int, fill, border color.NRGBA) {
	midX := (rect.Min.X + rect.Max.X) / 2
	halfW := math.Max(1, float64(rect.Dx())/2.0)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			distFromCenter := math.Abs(float64(x - midX))
			cutoffY := float64(rect.Max.Y-notchDepth) + float64(notchDepth)*(distFromCenter/halfW)
			if float64(y) > cutoffY {
				continue
			}
			isBorder := x == rect.Min.X || x == rect.Max.X-1 || math.Abs(float64(y)-cutoffY) < 1.2
			if isBorder {
				blendOver(dst, x, y, border)
			} else {
				blendOver(dst, x, y, fill)
			}
		}
	}
}

func (s *Service) paintFrostedBar(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	leftText := primaryRatingText(elements, cfg)
	rightText := strings.Join(bottomDetailParts(elements, cfg, ageAlreadyShown), " · ")
	if leftText == "" && rightText == "" {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	margin := max(12, int(math.Round(20*scale)))
	barH := max(36, int(math.Round(50*scale)))
	rect := image.Rect(margin, h-margin-barH, w-margin, h-margin)

	rounded(dst, rect, max(9, int(math.Round(12*scale))), color.NRGBA{R: 255, G: 255, B: 255, A: 68})
	rounded(dst, rect.Inset(1), max(8, int(math.Round(11*scale))), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 205})

	padX := max(12, int(math.Round(18*scale)))
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	muted := color.NRGBA{R: 224, G: 230, B: 238, A: 225}

	if leftText != "" {
		fScore, err := s.renderFace(math.Max(13, 19*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		dotR := max(4, int(math.Round(5.5*scale)))
		cy := rect.Min.Y + barH/2
		cx := rect.Min.X + padX + dotR
		if !cfg.HideDot {
			rounded(dst, image.Rect(cx-dotR, cy-dotR, cx+dotR, cy+dotR), dotR, scoreColor)
		}
		textX := rect.Min.X + padX
		if !cfg.HideDot {
			textX = cx + dotR + max(7, int(math.Round(10*scale)))
		}
		drawLeftText(dst, fScore, leftText, textX, rect, ink)
	}
	if rightText != "" {
		fMeta, err := s.renderFace(math.Max(11, 14.5*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		drawRightText(dst, fMeta, rightText, rect.Max.X-padX, rect, muted)
	}
	return nil
}

func (s *Service) paintScoreBar(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	leftText := primaryRatingText(elements, cfg)
	rightText := strings.Join(bottomDetailParts(elements, cfg, ageAlreadyShown), " · ")
	if leftText == "" && rightText == "" {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	stripH := max(44, int(math.Round(62*scale)))
	stripRect := image.Rect(0, h-stripH, w, h)
	draw.Draw(dst, stripRect, image.NewUniform(color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 215}), image.Point{}, draw.Over)

	margin := max(14, int(math.Round(24*scale)))
	textBand := image.Rect(margin, h-stripH+max(4, int(math.Round(6*scale))), w-margin, h-max(14, int(math.Round(20*scale))))
	ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
	muted := color.NRGBA{R: 224, G: 230, B: 238, A: 220}

	if leftText != "" {
		fScore, err := s.renderFace(math.Max(13, 18*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		drawLeftText(dst, fScore, leftText, margin, textBand, ink)
	}
	if rightText != "" {
		fMeta, err := s.renderFace(math.Max(11, 14*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		drawRightText(dst, fMeta, rightText, w-margin, textBand, muted)
	}
	// Proportional score progress track along the bottom edge.
	trackH := max(4, int(math.Round(6*scale)))
	trackY := h - max(8, int(math.Round(12*scale))) - trackH
	trackW := w - 2*margin
	trackRect := image.Rect(margin, trackY, margin+trackW, trackY+trackH)
	rounded(dst, trackRect, trackH/2, color.NRGBA{R: 255, G: 255, B: 255, A: 50})
	fillFrac := math.Max(0, math.Min(1, elements.NumericScore/10.0))
	if fillFrac > 0 {
		fillW := max(trackH, int(math.Round(float64(trackW)*fillFrac)))
		rounded(dst, image.Rect(margin, trackY, margin+fillW, trackY+trackH), trackH/2, scoreColor)
	}
	return nil
}

func (s *Service) paintMinimalistRating(dst *image.RGBA, elements PosterElements, cfg Settings, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	var parts []string
	if cfg.Details && elements.Year > 0 {
		parts = append(parts, fmt.Sprint(elements.Year))
	}
	if rt := primaryRatingText(elements, cfg); rt != "" {
		parts = append(parts, rt)
	}
	if !ageAlreadyShown && cfg.ShowAgeRating() && strings.TrimSpace(elements.ContentRating) != "" {
		parts = append(parts, strings.TrimSpace(elements.ContentRating))
	}
	if len(parts) == 0 {
		return nil
	}
	line := strings.Join(parts, "  ·  ")
	face, err := s.renderFace(math.Max(12, 16.5*scale))
	if err != nil {
		return err
	}
	defer face.Close()
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	band := image.Rect(0, h-max(34, int(math.Round(46*scale))), w, h-max(8, int(math.Round(12*scale))))
	drawCenteredTextWithShadow(dst, face, line, band, scoreColor)
	return nil
}

func (s *Service) paintCleanRating(dst *image.RGBA, elements PosterElements, cfg Settings, scoreColor color.NRGBA, ageAlreadyShown bool, scale float64) error {
	scoreText := primaryRatingText(elements, cfg)
	// Preserve natural runtime casing ("48m") rather than uppercasing.
	rightText := strings.Join(bottomDetailParts(elements, cfg, ageAlreadyShown), " · ")
	if scoreText == "" && rightText == "" {
		return nil
	}
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	margin := max(16, int(math.Round(26*scale)))
	band := image.Rect(margin, h-max(42, int(math.Round(54*scale))), w-margin, h-max(10, int(math.Round(14*scale))))

	if scoreText != "" {
		fScore, err := s.renderFace(math.Max(16, 25*scale))
		if err != nil {
			return err
		}
		defer fScore.Close()
		drawLeftTextWithShadow(dst, fScore, scoreText, margin, band, scoreColor)
	}
	if rightText != "" {
		fMeta, err := s.renderFace(math.Max(11, 15*scale))
		if err != nil {
			return err
		}
		defer fMeta.Close()
		drawRightTextWithShadow(dst, fMeta, rightText, w-margin, band, color.NRGBA{R: 240, G: 244, B: 248, A: 240})
	}
	return nil
}

// studioPillRow plans a strictly single-row bottom strip of rating (and optional
// detail) pills for cinema_glass and spotlight_solid so pills never stack into
// multi-row walls covering the poster.
type studioPillItem struct {
	text string
	rect image.Rectangle
}

func (s *Service) planStudioPillRow(w, h int, elements PosterElements, cfg Settings, ageAlreadyShown bool, scale float64) ([]studioPillItem, float64, int, int, error) {
	var labels []string
	if cfg.Ratings {
		for _, rl := range elements.RatingLabels {
			if clean := sanitizeLabel(rl); clean != "" {
				labels = append(labels, clean)
			}
		}
		if len(labels) == 0 && elements.NumericScore > 0 {
			labels = append(labels, primaryRatingText(elements, cfg))
		}
	}
	if det := bottomDetailParts(elements, cfg, ageAlreadyShown); len(det) > 0 {
		labels = append(labels, strings.Join(det, " · "))
	}
	if len(labels) == 0 {
		return nil, 0, 0, 0, nil
	}

	sc := func(v float64) int { return max(1, int(math.Round(v*scale))) }
	margin := max(12, sc(18))
	maxRowW := w - 2*margin
	baseFont := 14.5
	if cfg.Size == "large" || cfg.Size == "extra-large" {
		baseFont = 15.5
	} else if cfg.Size == "small" {
		baseFont = 12.5
	}

	// Try normal then progressively more compact single-row scales before dropping overflow pills.
	var bestItems []studioPillItem
	var bestFS float64
	var bestPadX, bestMarker int
	for _, fScale := range []float64{1.0, 0.88, 0.78} {
		fs := math.Max(10, baseFont*scale*fScale)
		face, err := s.renderFace(fs)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		padX := max(8, sc(12*fScale))
		gap := max(5, sc(8*fScale))
		pillH := max(26, sc(36*fScale))
		markerW := 0
		if !cfg.HideDot {
			markerW = max(9, sc(12*fScale))
		}
		y := h - margin - pillH
		if cfg.Position == "top" {
			y = margin
		}
		x := margin
		var items []studioPillItem
		allFit := true
		for _, label := range labels {
			pw := font.MeasureString(face, label).Ceil() + 2*padX + markerW
			if x+pw > w-margin {
				allFit = false
				break
			}
			items = append(items, studioPillItem{
				text: label,
				rect: image.Rect(x, y, x+pw, y+pillH),
			})
			x += pw + gap
		}
		face.Close()
		if len(items) > len(bestItems) {
			bestItems, bestFS, bestPadX, bestMarker = items, fs, padX, markerW
		}
		if allFit {
			return items, fs, padX, markerW, nil
		}
	}
	// Guarantee at least the first pill fits cleanly within maxRowW.
	if len(bestItems) == 0 && len(labels) > 0 {
		fs := math.Max(10, 11*scale)
		pillH := max(24, sc(30))
		y := h - margin - pillH
		if cfg.Position == "top" {
			y = margin
		}
		bestItems = []studioPillItem{{text: labels[0], rect: image.Rect(margin, y, margin+maxRowW, y+pillH)}}
		bestFS, bestPadX, bestMarker = fs, max(8, sc(10)), 0
	}
	return bestItems, bestFS, bestPadX, bestMarker, nil
}

func (s *Service) paintStudioPills(dst *image.RGBA, elements PosterElements, cfg Settings, tint, scoreColor, customAccent color.NRGBA, ageAlreadyShown bool, scale float64) error {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	items, fs, padX, markerW, err := s.planStudioPillRow(w, h, elements, cfg, ageAlreadyShown, scale)
	if err != nil || len(items) == 0 {
		return err
	}
	face, err := s.renderFace(fs)
	if err != nil {
		return err
	}
	defer face.Close()

	radius := max(7, int(math.Round(10*scale)))
	dotR := max(3, int(math.Round(3.5*scale)))
	for _, it := range items {
		r := it.rect
		ink := color.NRGBA{R: 248, G: 249, B: 251, A: 255}
		if cfg.Style == "solid" {
			fill := customAccent
			fill.A = 242
			rounded(dst, r, radius, fill)
			ink = readableInk(fill)
			if markerW > 0 {
				cy := r.Min.Y + r.Dy()/2
				cx := r.Min.X + padX + dotR
				rounded(dst, image.Rect(cx-dotR, cy-dotR, cx+dotR, cy+dotR), dotR, ink)
			}
		} else {
			rounded(dst, r, radius, color.NRGBA{R: 255, G: 255, B: 255, A: 72})
			rounded(dst, r.Inset(1), max(1, radius-1), color.NRGBA{R: tint.R, G: tint.G, B: tint.B, A: 212})
			if markerW > 0 {
				cy := r.Min.Y + r.Dy()/2
				cx := r.Min.X + padX + dotR
				rounded(dst, image.Rect(cx-dotR, cy-dotR, cx+dotR, cy+dotR), dotR, scoreColor)
			}
		}
		drawLeftText(dst, face, it.text, r.Min.X+padX+markerW, r, ink)
	}
	return nil
}

func primaryRatingText(elements PosterElements, cfg Settings) string {
	if !cfg.Ratings {
		return ""
	}
	if len(elements.RatingLabels) > 0 {
		if cfg.RatingStyle == "combined" {
			label := elements.RatingLabels[0]
			if !cfg.HideDenominator && !strings.Contains(label, "/") {
				return label + "/10"
			}
			return label
		}
		return strings.Join(elements.RatingLabels, " · ")
	}
	if elements.NumericScore > 0 {
		if cfg.HideDenominator {
			return fmt.Sprintf("%.1f", elements.NumericScore)
		}
		return fmt.Sprintf("%.1f/10", elements.NumericScore)
	}
	return ""
}

func sanitizeLabel(label string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 32 {
			return -1
		}
		return r
	}, label))
}

func baselineY(face font.Face, rect image.Rectangle) int {
	m := face.Metrics()
	return rect.Min.Y + (rect.Dy()-m.Height.Ceil())/2 + m.Ascent.Ceil()
}

func drawCenteredText(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rect.Min.X+(rect.Dx()-tw)/2, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawCenteredTextWithShadow(dst *image.RGBA, face font.Face, text string, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rect.Min.X+(rect.Dx()-tw)/2, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawLeftText(dst *image.RGBA, face font.Face, text string, x int, rect image.Rectangle, ink color.NRGBA) {
	dot := fixed.P(x, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawLeftTextWithShadow(dst *image.RGBA, face font.Face, text string, x int, rect image.Rectangle, ink color.NRGBA) {
	dot := fixed.P(x, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawRightText(dst *image.RGBA, face font.Face, text string, rightX int, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rightX-tw, baselineY(face, rect))
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

func drawRightTextWithShadow(dst *image.RGBA, face font.Face, text string, rightX int, rect image.Rectangle, ink color.NRGBA) {
	tw := font.MeasureString(face, text).Ceil()
	dot := fixed.P(rightX-tw, baselineY(face, rect))
	sh := font.Drawer{Dst: dst, Src: image.NewUniform(color.NRGBA{A: 210}), Face: face, Dot: dot.Add(fixed.P(0, 2))}
	sh.DrawString(text)
	d := font.Drawer{Dst: dst, Src: image.NewUniform(ink), Face: face, Dot: dot}
	d.DrawString(text)
}

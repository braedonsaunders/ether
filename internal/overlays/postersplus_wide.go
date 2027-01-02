package overlays

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/overlays/landscapelook"
)

// PostersPlus names a wide poster's settings landscape_<name>. The ones listed
// here also read the plain name, which a portrait poster shares.
var postersPlusSharedNames = map[string]bool{
	"vignette_poster_color_bottom": true, "vignette_color_ramp": true, "vignette_color_local": true, "vignette_color_style": true,
	"vignette_color_saturation": true, "vignette_color_lightness": true, "vignette_color_blur": true,
	"hide_genre": true, "hide_year": true, "hide_rating": true, "textless": true, "sash_mode": true, "sash_priority": true, "anime_foreign_sash": true, "meta_order": true, "badge_pos": true,
}

// wideMapper reads a link the way a wide poster does.
func (m *postersPlusMapper) wideMapper() *postersPlusMapper {
	view := map[string]string{}
	for name := range postersPlusSharedNames {
		if v, ok := m.params[name]; ok {
			view[name] = v
		}
	}
	for name, v := range m.params {
		if rest, ok := strings.CutPrefix(name, "landscape_"); ok && v != "" {
			view[rest] = v
		}
	}
	return &postersPlusMapper{params: view, used: map[string]bool{}}
}

// Depth as a share of the card's height and strength at the edge of the named
// bands on a wide poster, measured from its pictures.
var postersPlusWideBands = map[string]map[string][2]float64{
	"top":    {"low": {.23, .47}, "medium": {.28, .57}, "high": {.34, .66}},
	"bottom": {"low": {.30, .625}, "medium": {.38, .743}, "high": {.45, .828}},
}

func (m *postersPlusMapper) wideBand(edge, fallback string) (reach, opacity float64, on bool) {
	level := m.get(edge+"_gradient", fallback)
	if level == "off" || level == "false" {
		return 0, 0, false
	}
	preset, ok := postersPlusWideBands[edge][level]
	if !ok {
		preset = postersPlusWideBands[edge]["high"]
	}
	if level != "custom" {
		return preset[0], preset[1], true
	}
	opacity = m.num(edge+"_gradient_opacity", preset[1], 0, 255)
	if opacity > 1 {
		opacity /= 255
	}
	return m.num(edge+"_gradient_height", preset[0], 0, 1), opacity, true
}

// mapWide maps the link's wide poster onto the design's wide card. Every
// choice is written out, so that the card does not change with the poster.
func (m *postersPlusMapper) mapWide(font string) (*landscapelook.Settings, *InfoLine) {
	w := m.wideMapper()
	defer func() {
		for name := range w.used {
			m.used["landscape_"+name] = true
			if postersPlusSharedNames[name] {
				m.used[name] = true
			}
		}
	}()
	look := &landscapelook.Settings{Artwork: "textless", Font: font, Shade: "off"}
	switch {
	case w.get("art", "textless") == "original":
		look.Artwork = "original"
		m.row("Wide card: original artwork", "ready", "")
	case w.flag("textless", "false"):
		look.NoLogo = true
		m.row("Wide card: artwork without a logo", "ready", "")
	default:
		m.row("Wide card: artwork with title logo", "ready", "")
	}

	tone := func(name string) string {
		v := w.get(name, "true")
		if c := hexSetting(v); c != "" {
			look.TintColor = c
		}
		if !postersPlusTrue(v) {
			return "black"
		}
		return "colored"
	}
	if reach, opacity, on := w.wideBand("bottom", "high"); on {
		look.Shade, look.ShadeReach, look.ShadeOpacity = tone("vignette_poster_color_bottom"), reach, opacity
		m.row("Wide card: bottom shade", "ready", "")
	}
	topLevel := "off"
	if w.flag("vignette_top", "false") {
		topLevel = "high"
	}
	if reach, opacity, on := w.wideBand("top", topLevel); on {
		look.TopShade, look.TopShadeReach, look.TopShadeOpacity = tone("vignette_poster_color_top"), reach, opacity
		look.TopShadeWithBadge = w.flag("top_vignette_sash_only", "false")
		m.row("Wide card: top shade", "ready", "")
	}
	if look.Shade == "colored" || look.TopShade == "colored" {
		look.TintChroma = w.num("vignette_color_saturation", 2, .1, 4) / 2
		look.TintLight = max(.3, w.num("vignette_color_lightness", 1.3, .4, 2.5)/1.3)
		look.TintFlat = !w.flag("vignette_color_ramp", "true")
		if w.flag("vignette_color_local", "false") {
			look.TintRegion = "bands"
		}
		switch w.get("vignette_color_style", "shade") {
		case "muted":
			look.TintStyle = "muted"
		case "reference":
			look.TintStyle = "exact"
		}
	}

	place := func(name, fallback string, choices ...string) string {
		v := strings.ReplaceAll(w.get(name, fallback), "_", "-")
		if slices.Contains(choices, v) {
			return v
		}
		return fallback
	}
	corners := []string{"top-left", "top-right", "bottom-left", "bottom-right"}
	look.Badge = "off"
	if w.get("sash_mode", "") != "hidden" {
		look.Badge = "on"
		look.BadgeLabels = w.facts(m, "Wide card badge labels")
		look.BadgeFacts = downgradeSashFacts(look.BadgeLabels)
		if len(look.BadgeLabels) == 0 {
			look.Badge = "off"
		}
		look.BadgeAnchor = place("badge_pos", "top-left", corners...)
		look.BadgeByLogo = w.get("badge_pos", "") == "logo"
		look.BadgeStyle = place("badge_style", "glass", "glass", "black", "silver", "gold")
		look.BadgeShape = place("badge_shape", "pill", "pill", "chip")
		if v := w.get("badge_case", "auto"); v == "upper" || v == "mixed" {
			look.BadgeCase = v
		}
		look.BadgeTextColor = hexSetting(w.get("badge_text_color", ""))
		look.BadgeScale = w.num("badge_scale", 1, .5, 2.5)
		look.BadgeWidth = w.num("badge_width", 1, .5, 2)
		look.BadgeHeight = w.num("badge_height", 1, .5, 2)
		look.BadgeLabelScale = w.num("badge_font", 1, .5, 1.5)
		look.BadgeX, look.BadgeY = w.num("badge_x", 0, -.1, .5), w.num("badge_y", 0, -.1, .5)
		look.BadgeSaturation = max(.01, w.num("badge_saturation", 1, 0, 2))
		look.BadgeOpacity = max(.01, w.num("badge_opacity", .9, 0, 1))
		glass := max(.01, w.num("badge_glass_opacity", .86, 0, 1))
		if look.BadgeStyle == "glass" {
			look.BadgeOpacity = glass
		}
		link := w.get("color_link", "badge_follows_vignette")
		look.BadgeOwnColor = link == "off"
		m.row("Wide card: badge", "ready", "")
		if link == "vignette_follows_badge" && look.Shade == "colored" {
			m.row("Wide card: shade in the badge's colour", "adjusted", "gradient")
		}
		if w.flag("winner_star", "false") {
			m.row("Wide card: star before award winners", "skipped", "data_source")
		}
		if style := w.get("trending_style", "sash"); style == "number" || style == "ribbon" {
			m.row("Wide card: trending "+style, "adjusted", "closest")
		}
	} else {
		m.row("Wide card: no badge", "ready", "")
	}

	logo := place("logo_pos", "left", "left", "center", "right", "top-left", "top-center", "top-right")
	look.LogoAnchor, look.LogoTop = strings.CutPrefix(logo, "top-")
	look.LogoScale = w.num("logo_scale", 1, .5, 1.5)

	hidden := map[string]bool{"genre": w.flag("hide_genre", "false"), "year": w.flag("hide_year", "false"), "rating": w.flag("hide_rating", "false")}
	look.Details = []string{}
	for _, field := range w.metaOrder([]string{"genre", "year", "rating"}) {
		if hidden[field] {
			continue
		}
		if field == "rating" {
			field = "score"
		}
		look.Details = append(look.Details, field)
	}
	mode := w.get("rating_mode", "line")
	if len(look.Details) > 0 || mode != "line" {
		m.row("Wide card: details line", "ready", "")
	}
	if where := place("info_pos", "auto", append(corners, "top-center", "bottom-center")...); where != "auto" {
		look.DetailsPos = where
	}
	look.DetailsCenter = w.flag("info_center", "false")
	look.DetailsScale = w.num("info_scale", 1, .5, 2)
	look.DetailsMark = place("separator", "bullet", "bullet", "pip")
	mark := "bullet"
	if w.flag("score_star", "false") {
		mark = "star"
	}
	look.ScoreMark = place("rating_separator", mark, "bullet", "pip", "star", "bullet-star", "pip-star")
	look.ScoreOutOf10 = w.flag("score_out_of_10", "false")
	if w.flag("rating_badges", "false") {
		m.row("Wide card: rating logos", "adjusted", "closest")
		for _, name := range []string{"rating_badge_list", "rating_badge_max", "rating_badge_scale", "rating_badge_style"} {
			w.used[name] = true
		}
	}

	var line *InfoLine
	switch mode {
	case "rating_bar":
		line = &InfoLine{Kind: "ratingBar", Fields: []string{"rating"}, Size: .066, Y: .9, Color: labelDefaultColor, Palette: w.palette(false),
			Bar: &ScoreBar{Edge: true, Glow: &ScoreGlow{
				Threshold: int(w.num("score_glow_threshold", 85, 0, 100)), Blur: w.num("score_glow_blur", 1, 0, 50), Alpha: int(w.num("score_glow_alpha", 40, 0, 255)),
			}}}
		if c := w.get("score_glow_color", ""); c == "match" {
			line.Bar.Glow.Color = c
		} else {
			line.Bar.Glow.Color = hexSetting(c)
		}
		m.row("Wide card: score strip", "ready", "")
	case "bar":
		line = w.barLine(hidden["genre"], hidden["year"], hidden["rating"])
		if line == nil {
			m.row("Wide card: bar", "adjusted", "closest")
			break
		}
		line.Plate.Height *= 1.28
		line.Size = .0315 * w.num("bar_font_size_ratio", .55, .15, .7) / .55
		m.row("Wide card: bar", "ready", "")
	}
	if w.get("badge_display_mode", "0") == "7" || w.flag("graphic_badges", "false") {
		m.row("Wide card: graphic badges", "skipped", "no_match")
	}
	if w.flag("greyscale", "false") || w.flag("greyscale_logo", "false") || w.flag("greyscale_rating", "false") {
		m.row("Wide card: grey while a film is in cinemas", "skipped", "no_match")
	}
	// The rows these made in the wide view are the design's too.
	m.out.Report = append(m.out.Report, w.out.Report...)
	return look, line
}

// hexSetting is a link's RRGGBB as #rrggbb, or "" where it is not a colour.
func hexSetting(v string) string {
	if v = "#" + strings.ToLower(strings.TrimPrefix(strings.TrimSpace(v), "#")); validHex(v) {
		return v
	}
	return ""
}

package overlays

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/ratings"
)

// Studio visual modes are additive, clean-room rendering primitives inspired by
// preset-driven poster studios. When left empty on Settings, Ether preserves its
// classic pill badge compositor so existing configurations remain unchanged.
const (
	ArtworkModeOriginal = "original"
	ArtworkModeTextless = "textless"

	VignetteNone   = "none"
	VignetteDark   = "dark"
	VignetteTinted = "tinted"

	RatingLayoutPills      = "pills"
	RatingLayoutFrostedBar = "frosted_bar"
	RatingLayoutScoreBar   = "score_bar"
	RatingLayoutMinimalist = "minimalist"
	RatingLayoutClean      = "clean"
	RatingLayoutOff        = "off"

	RatingPaletteTiered = "tiered"
	RatingPalettePoster = "poster"
	RatingPaletteAccent = "accent"

	RibbonShapePill   = "pill"
	RibbonShapeNotch  = "notch"
	RibbonShapeSash   = "sash"
	RibbonShapeBanner = "banner"
	RibbonShapeTop    = "top_strip"
	RibbonShapeBottom = "bottom_strip"
	RibbonShapeOff    = "off"

	RibbonFinishFrosted = "frosted"
	RibbonFinishFilled  = "filled"

	QualityStylePills      = "pills"
	QualityStyleBookmark   = "bookmark"
	QualityStyleEdgePill   = "edge_pill"
	QualityStyleQualityAge = "quality_age"
	QualityStyleIconRow    = "icon_row"
	QualityStyleAgeOnly    = "age_only"
	QualityStyleOff        = "off"
)

// Scope identifies the library and frontend client requesting a poster so
// per-library and per-client style rules can resolve deterministically without
// extra database queries.
type Scope struct {
	Library string
	Client  string
}

type scopeContextKey struct{}

// WithScope attaches a library/client scope to ctx for poster styling and
// version hashing. Empty fields match default settings.
func WithScope(ctx context.Context, library, client string) context.Context {
	lib := strings.TrimSpace(library)
	cli := strings.ToLower(strings.TrimSpace(client))
	if lib == "" && cli == "" {
		return ctx
	}
	return context.WithValue(ctx, scopeContextKey{}, Scope{Library: lib, Client: cli})
}

// ScopeFromContext extracts any library/client scope attached via WithScope.
func ScopeFromContext(ctx context.Context) Scope {
	if ctx == nil {
		return Scope{}
	}
	if sc, ok := ctx.Value(scopeContextKey{}).(Scope); ok {
		return sc
	}
	return Scope{}
}

// StyleOverride holds optional field-level overrides applied by a Preset or
// StyleRule on top of the server's base Settings.
type StyleOverride struct {
	Canvas          *CanvasDesign `json:"canvas,omitempty"`
	Enabled         *bool         `json:"enabled,omitempty"`
	Status          *bool         `json:"status,omitempty"`
	Quality         *bool         `json:"quality,omitempty"`
	Ratings         *bool         `json:"ratings,omitempty"`
	Details         *bool         `json:"details,omitempty"`
	EpisodeBadges   *bool         `json:"episodeBadges,omitempty"`
	Landscape       *bool         `json:"landscape,omitempty"`
	AgeRating       *bool         `json:"ageRating,omitempty"`
	Style           string        `json:"style,omitempty"`
	Position        string        `json:"position,omitempty"`
	Size            string        `json:"size,omitempty"`
	Accent          string        `json:"accent,omitempty"`
	RatingStyle     string        `json:"ratingStyle,omitempty"`
	ArtworkMode     string        `json:"artworkMode,omitempty"`
	LogoSize        string        `json:"logoSize,omitempty"`
	Vignette        string        `json:"vignette,omitempty"`
	RatingLayout    string        `json:"ratingLayout,omitempty"`
	RatingPalette   string        `json:"ratingPalette,omitempty"`
	RibbonShape     string        `json:"ribbonShape,omitempty"`
	RibbonTrigger   string        `json:"ribbonTrigger,omitempty"`
	RibbonText      string        `json:"ribbonText,omitempty"`
	RibbonColor     string        `json:"ribbonColor,omitempty"`
	RibbonFinish    string        `json:"ribbonFinish,omitempty"`
	QualityStyle    string        `json:"qualityStyle,omitempty"`
	HideDenominator *bool         `json:"hideDenominator,omitempty"`
	HideDot         *bool         `json:"hideDot,omitempty"`
}

// StyleRule scopes a poster style override to a specific library, client
// family, or both. Specificity order: library+client > library > client > base.
type StyleRule struct {
	ID       string        `json:"id"`
	Name     string        `json:"name,omitempty"`
	Library  string        `json:"library,omitempty"`
	Client   string        `json:"client,omitempty"`
	Preset   string        `json:"preset,omitempty"`
	Override StyleOverride `json:"override,omitempty"`
}

// Preset is a curated clean-room poster studio look exposed to the console and
// usable directly by StyleRule.Preset.
type Preset struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Override    StyleOverride `json:"override"`
}

func boolPtr(v bool) *bool { return &v }

// Presets returns the built-in curated Poster Studio presets.
func Presets() []Preset {
	return []Preset{
		{
			ID:          "frosted_notch",
			Name:        "Frosted Bar + Notch",
			Description: "Textless poster with clearlogo, frosted bottom rating bar, top status notch, and corner quality mark",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteTinted,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutFrostedBar,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleBookmark,
			},
		},
		{
			ID:          "tinted_sash",
			Name:        "Tinted Mini + Sash",
			Description: "Poster-tinted bottom vignette, minimalist year and score line, and diagonal corner sash",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteTinted,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutMinimalist,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeSash,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "scorebar_notch",
			Name:        "Score Bar + Notch",
			Description: "Color-coded score bar along the bottom edge with clearlogo and top status notch",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteDark,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutScoreBar,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleQualityAge,
			},
		},
		{
			ID:          "clean_sash",
			Name:        "Clean Text + Sash",
			Description: "Crisp numeric score and details on a soft dark scrim with frosted diagonal sash and quality pill",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(true),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeTextless,
				LogoSize:        "medium",
				Vignette:        VignetteDark,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutClean,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeSash,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "original_min",
			Name:        "Original Art Minimal",
			Description: "Keeps original poster typography intact with compact top notch and minimalist footer",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteNone,
				RatingStyle:     "combined",
				RatingLayout:    RatingLayoutMinimalist,
				RatingPalette:   RatingPaletteTiered,
				RibbonShape:     RibbonShapeNotch,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleBookmark,
			},
		},
		{
			ID:          "cinema_glass",
			Name:        "Cinema Glass",
			Description: "Translucent glass pills anchored cleanly along one compact bottom row",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				Style:           "glass",
				Position:        "bottom",
				RatingStyle:     "sources",
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteDark,
				RatingLayout:    RatingLayoutPills,
				RatingPalette:   RatingPaletteAccent,
				RibbonShape:     RibbonShapePill,
				RibbonFinish:    RibbonFinishFrosted,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "spotlight_solid",
			Name:        "Spotlight Solid",
			Description: "High-contrast solid accent pills sized for TV distance in a single compact row",
			Override: StyleOverride{
				Enabled:         boolPtr(true),
				Status:          boolPtr(true),
				Quality:         boolPtr(true),
				Ratings:         boolPtr(true),
				Details:         boolPtr(false),
				HideDenominator: boolPtr(true),
				Style:           "solid",
				Position:        "bottom",
				Size:            "large",
				RatingStyle:     "sources",
				ArtworkMode:     ArtworkModeOriginal,
				Vignette:        VignetteDark,
				RatingLayout:    RatingLayoutPills,
				RatingPalette:   RatingPaletteAccent,
				RibbonShape:     RibbonShapePill,
				RibbonFinish:    RibbonFinishFilled,
				QualityStyle:    QualityStyleEdgePill,
			},
		},
		{
			ID:          "clean_posters",
			Name:        "Clean Posters",
			Description: "No visual overlays while preserving pinned artwork and language localization",
			Override: StyleOverride{
				Enabled:      boolPtr(true),
				Status:       boolPtr(false),
				Quality:      boolPtr(false),
				Ratings:      boolPtr(false),
				Details:      boolPtr(false),
				ArtworkMode:  ArtworkModeOriginal,
				Vignette:     VignetteNone,
				RatingLayout: RatingLayoutOff,
				RibbonShape:  RibbonShapeOff,
				QualityStyle: QualityStyleOff,
			},
		},
	}
}

func presetByID(id string) (Preset, bool) {
	id = strings.TrimSpace(id)
	for _, p := range Presets() {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// ApplyOverride merges a StyleOverride onto base settings without mutating base.
func ApplyOverride(base Settings, ov StyleOverride) Settings {
	out := base
	if ov.Canvas != nil {
		out.Canvas = ov.Canvas
	}
	if ov.Enabled != nil {
		out.Enabled = *ov.Enabled
	}
	if ov.Status != nil {
		out.Status = *ov.Status
	}
	if ov.Quality != nil {
		out.Quality = *ov.Quality
	}
	if ov.Ratings != nil {
		out.Ratings = *ov.Ratings
	}
	if ov.Details != nil {
		out.Details = *ov.Details
	}
	if ov.EpisodeBadges != nil {
		v := *ov.EpisodeBadges
		out.EpisodeBadges = &v
	}
	if ov.Landscape != nil {
		out.Landscape = *ov.Landscape
	}
	if ov.AgeRating != nil {
		v := *ov.AgeRating
		out.AgeRating = &v
	}
	if ov.Style != "" {
		out.Style = ov.Style
	}
	if ov.Position != "" {
		out.Position = ov.Position
	}
	if ov.Size != "" {
		out.Size = ov.Size
	}
	if ov.Accent != "" {
		out.Accent = ov.Accent
	}
	if ov.RatingStyle != "" {
		out.RatingStyle = ov.RatingStyle
	}
	if ov.ArtworkMode != "" {
		out.ArtworkMode = ov.ArtworkMode
	}
	if ov.LogoSize != "" {
		out.LogoSize = ov.LogoSize
	}
	if ov.Vignette != "" {
		out.Vignette = ov.Vignette
	}
	if ov.RatingLayout != "" {
		out.RatingLayout = ov.RatingLayout
	}
	if ov.RatingPalette != "" {
		out.RatingPalette = ov.RatingPalette
	}
	if ov.RibbonShape != "" {
		out.RibbonShape = ov.RibbonShape
	}
	if ov.RibbonTrigger != "" {
		out.RibbonTrigger = ov.RibbonTrigger
	}
	if ov.RibbonText != "" {
		out.RibbonText = ov.RibbonText
	}
	if ov.RibbonColor != "" {
		out.RibbonColor = ov.RibbonColor
	}
	if ov.RibbonFinish != "" {
		out.RibbonFinish = ov.RibbonFinish
	}
	if ov.QualityStyle != "" {
		out.QualityStyle = ov.QualityStyle
	}
	if ov.HideDenominator != nil {
		out.HideDenominator = *ov.HideDenominator
	}
	if ov.HideDot != nil {
		out.HideDot = *ov.HideDot
	}
	return normalizeSettings(out)
}

// ApplyPreset merges a named preset onto base settings. Unknown preset IDs
// return base unchanged and false.
func ApplyPreset(base Settings, presetID string) (Settings, bool) {
	p, ok := presetByID(presetID)
	if !ok {
		return base, false
	}
	return ApplyOverride(base, p.Override), true
}

// ResolveSettings selects the most specific matching StyleRule for (library,
// client) and applies its preset and field overrides on top of base.
// Specificity: exact library+client (3) > exact library (2) > exact client (1).
func ResolveSettings(base Settings, library, client string) Settings {
	lib := strings.TrimSpace(library)
	cli := strings.ToLower(strings.TrimSpace(client))
	if len(base.Rules) == 0 || (lib == "" && cli == "") {
		return base
	}
	bestRank := 0
	var best *StyleRule
	for i := range base.Rules {
		r := &base.Rules[i]
		rLib := strings.TrimSpace(r.Library)
		rCli := strings.ToLower(strings.TrimSpace(r.Client))
		if rLib == "" && rCli == "" {
			continue
		}
		if rLib != "" && !strings.EqualFold(rLib, lib) {
			continue
		}
		if rCli != "" && rCli != cli {
			continue
		}
		rank := 0
		switch {
		case rLib != "" && rCli != "":
			rank = 3
		case rLib != "":
			rank = 2
		case rCli != "":
			rank = 1
		}
		if rank > bestRank {
			bestRank = rank
			best = r
		}
	}
	if best == nil {
		return base
	}
	resolved := base
	resolved.Rules = nil // avoid recursive resolution on the resolved copy
	if best.Preset != "" {
		if applied, ok := ApplyPreset(resolved, best.Preset); ok {
			resolved = applied
		}
	}
	resolved = ApplyOverride(resolved, best.Override)
	return resolved
}

// UsesStudioCompositor reports whether settings enable any clean-room Poster
// Studio visual feature beyond Ether's legacy unset-studio pill renderer.
func (v Settings) UsesStudioCompositor() bool {
	if v.Canvas != nil || v.ArtworkMode != "" || v.Vignette != "" || v.RatingLayout != "" || v.RibbonShape != "" || v.RibbonTrigger != "" || v.RibbonText != "" || v.RibbonColor != "" || v.QualityStyle != "" {
		return true
	}
	return false
}

// ShowAgeRating reports whether content ratings (PG-13, TV-MA, etc.) are
// allowed in studio quality/age badges. Defaults to true when unspecified.
func (v Settings) ShowAgeRating() bool {
	return v.AgeRating == nil || *v.AgeRating
}

// formatLeavingDate formats a scheduled expiry date cleanly for posters without
// exposing internal terms like "ROW", adapting month/day order to viewer locale.
func formatLeavingDate(when time.Time, lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	l = strings.ReplaceAll(l, "_", "-")
	switch {
	case l == "" || l == "en" || strings.HasPrefix(l, "en-us") || strings.HasPrefix(l, "en-ca"):
		return "Leaving " + when.Format("Jan 2")
	case strings.HasPrefix(l, "ja") || strings.HasPrefix(l, "zh") || strings.HasPrefix(l, "ko"):
		return "Leaving " + when.Format("01/02")
	default:
		return "Leaving " + when.Format("2 Jan")
	}
}

// studioRatingSourceName maps canonical provider keys to concise poster labels.
func studioRatingSourceName(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "imdb":
		return "IMDb"
	case "tomatoes", "rotten", "rottentomatoes", "rt":
		return "RT"
	case "metacritic", "mc":
		return "MC"
	case "tmdb":
		return "TMDB"
	case "letterboxd", "lb":
		return "LB"
	case "trakt":
		return "Trakt"
	case "mal":
		return "MAL"
	case "anilist":
		return "AniList"
	case "kitsu":
		return "Kitsu"
	default:
		return strings.ToUpper(strings.TrimSpace(source))
	}
}

// formatStudioRatingBadge formats a single rating badge cleanly for posters:
// 100-point scales render as integer percentages ("RT 94%"), while 10-point
// and 5-point scales render compactly ("IMDb 7.2", "LB 4.1").
func formatStudioRatingBadge(b ratings.Badge, hideDenom bool) string {
	name := studioRatingSourceName(b.Source)
	if b.Scale == 100 {
		return fmt.Sprintf("%s %.0f%%", name, math.Round(b.Value))
	}
	if hideDenom || b.Scale == 10 {
		return fmt.Sprintf("%s %.1f", name, b.Value)
	}
	return fmt.Sprintf("%s %.1f/%.0f", name, b.Value, b.Scale)
}

func normalizeStudioSettings(v Settings) Settings {
	v.ArtworkMode = strings.ToLower(strings.TrimSpace(v.ArtworkMode))
	v.LogoSize = strings.ToLower(strings.TrimSpace(v.LogoSize))
	v.Vignette = strings.ToLower(strings.TrimSpace(v.Vignette))
	v.RatingLayout = strings.ToLower(strings.TrimSpace(v.RatingLayout))
	v.RatingPalette = strings.ToLower(strings.TrimSpace(v.RatingPalette))
	v.RibbonShape = strings.ToLower(strings.TrimSpace(v.RibbonShape))
	v.RibbonTrigger = strings.ToLower(strings.TrimSpace(v.RibbonTrigger))
	v.RibbonText = sanitizeLabel(v.RibbonText)
	v.RibbonColor = strings.ToLower(strings.TrimSpace(v.RibbonColor))
	v.RibbonFinish = strings.ToLower(strings.TrimSpace(v.RibbonFinish))
	v.QualityStyle = strings.ToLower(strings.TrimSpace(v.QualityStyle))
	if len(v.Rules) > 0 {
		clean := make([]StyleRule, len(v.Rules))
		for i, r := range v.Rules {
			r.ID = strings.TrimSpace(r.ID)
			r.Name = strings.TrimSpace(r.Name)
			r.Library = strings.TrimSpace(r.Library)
			r.Client = strings.ToLower(strings.TrimSpace(r.Client))
			r.Preset = strings.ToLower(strings.TrimSpace(r.Preset))
			r.Override = normalizeStyleOverride(r.Override)
			clean[i] = r
		}
		v.Rules = clean
	} else {
		v.Rules = nil
	}
	if v.Canvas != nil {
		v.Enabled = v.hasDesign()
	}
	return v
}

func normalizeStyleOverride(ov StyleOverride) StyleOverride {
	ov.Style = strings.ToLower(strings.TrimSpace(ov.Style))
	ov.Position = strings.ToLower(strings.TrimSpace(ov.Position))
	ov.Size = strings.ToLower(strings.TrimSpace(ov.Size))
	ov.Accent = strings.ToLower(strings.TrimSpace(ov.Accent))
	ov.RatingStyle = strings.ToLower(strings.TrimSpace(ov.RatingStyle))
	ov.ArtworkMode = strings.ToLower(strings.TrimSpace(ov.ArtworkMode))
	ov.LogoSize = strings.ToLower(strings.TrimSpace(ov.LogoSize))
	ov.Vignette = strings.ToLower(strings.TrimSpace(ov.Vignette))
	ov.RatingLayout = strings.ToLower(strings.TrimSpace(ov.RatingLayout))
	ov.RatingPalette = strings.ToLower(strings.TrimSpace(ov.RatingPalette))
	ov.RibbonShape = strings.ToLower(strings.TrimSpace(ov.RibbonShape))
	ov.RibbonTrigger = strings.ToLower(strings.TrimSpace(ov.RibbonTrigger))
	ov.RibbonText = sanitizeLabel(ov.RibbonText)
	ov.RibbonColor = strings.ToLower(strings.TrimSpace(ov.RibbonColor))
	ov.RibbonFinish = strings.ToLower(strings.TrimSpace(ov.RibbonFinish))
	ov.QualityStyle = strings.ToLower(strings.TrimSpace(ov.QualityStyle))
	return ov
}

func validateStudioSettings(v Settings) error {
	if err := validateCanvas(v.Canvas); err != nil {
		return err
	}
	switch v.ArtworkMode {
	case "", ArtworkModeOriginal, ArtworkModeTextless:
	default:
		return errors.New("artworkMode must be original or textless")
	}
	switch v.LogoSize {
	case "", "small", "medium", "large":
	default:
		return errors.New("logoSize must be small, medium, or large")
	}
	switch v.Vignette {
	case "", VignetteNone, VignetteDark, VignetteTinted:
	default:
		return errors.New("vignette must be none, dark, or tinted")
	}
	switch v.RatingLayout {
	case "", RatingLayoutPills, RatingLayoutFrostedBar, RatingLayoutScoreBar, RatingLayoutMinimalist, RatingLayoutClean, RatingLayoutOff:
	default:
		return errors.New("ratingLayout must be pills, frosted_bar, score_bar, minimalist, clean, or off")
	}
	switch v.RatingPalette {
	case "", RatingPaletteTiered, RatingPalettePoster, RatingPaletteAccent:
	default:
		return errors.New("ratingPalette must be tiered, poster, or accent")
	}
	switch v.RibbonShape {
	case "", RibbonShapePill, RibbonShapeNotch, RibbonShapeSash, RibbonShapeBanner, RibbonShapeTop, RibbonShapeBottom, RibbonShapeOff:
	default:
		return errors.New("unknown ribbon shape")
	}
	switch v.RibbonTrigger {
	case "", "automatic", "new", "leaving", "quality", "collection", "custom":
	default:
		return errors.New("unknown ribbon trigger")
	}
	if utf8.RuneCountInString(v.RibbonText) > 40 {
		return errors.New("ribbon text must be 40 characters or fewer")
	}
	if v.RibbonColor != "" && v.RibbonColor != "artwork" {
		if len(v.RibbonColor) != 7 || v.RibbonColor[0] != '#' {
			return errors.New("ribbon color must be a six-digit hex color")
		}
		if _, err := hex.DecodeString(v.RibbonColor[1:]); err != nil {
			return errors.New("ribbon color must be a six-digit hex color")
		}
	}
	switch v.RibbonFinish {
	case "", RibbonFinishFrosted, RibbonFinishFilled:
	default:
		return errors.New("ribbonFinish must be frosted or filled")
	}
	switch v.QualityStyle {
	case "", QualityStylePills, QualityStyleBookmark, QualityStyleEdgePill, QualityStyleQualityAge, QualityStyleIconRow, QualityStyleAgeOnly, QualityStyleOff:
	default:
		return errors.New("qualityStyle must be pills, bookmark, edge_pill, quality_age, icon_row, age_only, or off")
	}
	if len(v.Rules) > 32 {
		return errors.New("maximum 32 style rules")
	}
	seenIDs := make(map[string]bool, len(v.Rules))
	for i, r := range v.Rules {
		if len(r.ID) > 64 || len(r.Name) > 80 || len(r.Library) > 80 {
			return fmt.Errorf("style rule %d exceeds maximum length", i)
		}
		if r.ID != "" {
			if seenIDs[r.ID] {
				return fmt.Errorf("duplicate style rule id %q", r.ID)
			}
			seenIDs[r.ID] = true
		}
		if r.Library == "" && r.Client == "" {
			return fmt.Errorf("style rule %d must target a library or client", i)
		}
		switch r.Client {
		case "", "plex", "mediabrowser", "vela", "silo", "stremio":
		default:
			return fmt.Errorf("style rule %d has unknown client %q", i, r.Client)
		}
		if r.Preset != "" {
			if _, ok := presetByID(r.Preset); !ok {
				return fmt.Errorf("style rule %d references unknown preset %q", i, r.Preset)
			}
		}
		merged := ApplyOverride(Settings{}, r.Override)
		merged.Rules = nil
		if err := validateSettings(merged); err != nil {
			return fmt.Errorf("style rule %d: %w", i, err)
		}
	}
	return nil
}

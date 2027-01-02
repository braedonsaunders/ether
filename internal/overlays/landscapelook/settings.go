// Package landscapelook holds how a design looks on a wide card. A card is
// drawn 563 high in every length below, and scales from there.
package landscapelook

import (
	"errors"
	"slices"
)

// Settings is a design's wide card. Zero values draw the standard card: the
// logo bottom left, "Genre • Year • Score" bottom right, the badge top left.
//
// v0.4.2 refuses a design with a value it does not know in shade, badgeAnchor,
// logoAnchor or detailsAlign, and skips fields it does not know. What came
// after it has a field of its own, so that going back keeps the posters.
type Settings struct {
	// Artwork is the wide card's own kind of picture, "original" or
	// "textless"; empty follows the poster's.
	Artwork string `json:"artwork,omitempty"`
	// NoLogo leaves textless artwork without a logo or a typed title.
	NoLogo bool   `json:"noLogo,omitempty"`
	Font   string `json:"font,omitempty"`

	Shade        string  `json:"shade,omitempty"` // off, black or colored
	ShadeReach   float64 `json:"shadeReach,omitempty"`
	ShadeOpacity float64 `json:"shadeOpacity,omitempty"`

	TopShade          string  `json:"topShade,omitempty"`
	TopShadeReach     float64 `json:"topShadeReach,omitempty"`
	TopShadeOpacity   float64 `json:"topShadeOpacity,omitempty"`
	TopShadeWithBadge bool    `json:"topShadeWithBadge,omitempty"`

	// TintColor is a coloured shade's own #rrggbb; empty picks one from the
	// art, by the fields after it.
	TintColor  string  `json:"tintColor,omitempty"`
	TintChroma float64 `json:"tintChroma,omitempty"`
	TintLight  float64 `json:"tintLight,omitempty"`
	TintRegion string  `json:"tintRegion,omitempty"` // whole or bands
	TintStyle  string  `json:"tintStyle,omitempty"`  // shade, muted or exact
	TintFlat   bool    `json:"tintFlat,omitempty"`

	Badge           string  `json:"badge,omitempty"` // "" follows the poster's ribbon, on or off
	BadgeAnchor     string  `json:"badgeAnchor,omitempty"`
	BadgeStyle      string  `json:"badgeStyle,omitempty"` // glass, black, silver or gold
	BadgeShape      string  `json:"badgeShape,omitempty"` // pill or chip
	BadgeCase       string  `json:"badgeCase,omitempty"`  // upper or mixed
	BadgeTextColor  string  `json:"badgeTextColor,omitempty"`
	BadgeScale      float64 `json:"badgeScale,omitempty"`
	BadgeLabelScale float64 `json:"badgeLabelScale,omitempty"`
	BadgeWidth      float64 `json:"badgeWidth,omitempty"`
	BadgeHeight     float64 `json:"badgeHeight,omitempty"`
	BadgeX          float64 `json:"badgeX,omitempty"`
	BadgeY          float64 `json:"badgeY,omitempty"`
	BadgeOpacity    float64 `json:"badgeOpacity,omitempty"`
	BadgeSaturation float64 `json:"badgeSaturation,omitempty"`
	// BadgeOwnColor keeps the badge on the art's colour behind it when the
	// shade is coloured; otherwise the badge takes the shade's.
	BadgeOwnColor bool `json:"badgeOwnColor,omitempty"`
	// BadgeByLogo stands the badge at the logo instead of in its corner.
	BadgeByLogo bool `json:"badgeByLogo,omitempty"`
	// BadgeFacts is what the badge picks from, in order. Empty follows the
	// poster's ribbon.
	BadgeFacts []string `json:"badgeFacts,omitempty"`
	// BadgeLabels carries the complete imported priority when one is set.
	BadgeLabels []string `json:"badgeLabels,omitempty"`

	LogoAnchor string  `json:"logoAnchor,omitempty"`
	LogoTop    bool    `json:"logoTop,omitempty"` // in the top row, not the bottom one
	LogoScale  float64 `json:"logoScale,omitempty"`
	LogoWidth  float64 `json:"logoWidth,omitempty"`
	LogoHeight float64 `json:"logoHeight,omitempty"`

	// Details lists what the line prints, in order: genre, year, score. Nil
	// follows the poster's switches.
	Details       []string `json:"details,omitempty"`
	DetailsPos    string   `json:"detailsPos,omitempty"`
	DetailsAlign  string   `json:"detailsAlign,omitempty"`
	DetailsCenter bool     `json:"detailsCenter,omitempty"`
	DetailsScale  float64  `json:"detailsScale,omitempty"`
	DetailsMark   string   `json:"detailsMark,omitempty"` // bullet or pip
	ScoreMark     string   `json:"scoreMark,omitempty"`   // bullet, pip, star, bullet-star or pip-star
	ScoreOutOf10  bool     `json:"scoreOutOf10,omitempty"`
}

var sixPlaces = []string{"bottom-left", "bottom-center", "bottom-right", "top-left", "top-center", "top-right"}

func (s Settings) Validate() error {
	one := func(value string, choices ...string) bool { return value == "" || slices.Contains(choices, value) }
	for _, ok := range []bool{
		one(s.Artwork, "original", "textless"),
		one(s.Shade, "off", "black", "colored"), one(s.TopShade, "off", "black", "colored"),
		one(s.TintRegion, "whole", "bands"), one(s.TintStyle, "shade", "muted", "exact"),
		one(s.Badge, "on", "off"), one(s.BadgeAnchor, "top-left", "top-right", "bottom-left", "bottom-right"),
		one(s.BadgeStyle, "glass", "black", "silver", "gold"), one(s.BadgeShape, "pill", "chip"),
		one(s.BadgeCase, "upper", "mixed"),
		one(s.LogoAnchor, "left", "center", "right", "top-left"),
		one(s.DetailsPos, sixPlaces...), one(s.DetailsAlign, "left", "center", "right"),
		one(s.DetailsMark, "bullet", "pip"), one(s.ScoreMark, "bullet", "pip", "star", "bullet-star", "pip-star"),
		between(s.ShadeReach, 0, 1), between(s.ShadeOpacity, 0, 1), between(s.TopShadeReach, 0, 1), between(s.TopShadeOpacity, 0, 1),
		between(s.TintChroma, 0, 2), between(s.TintLight, 0, 2),
		between(s.BadgeScale, 0, 3), between(s.BadgeLabelScale, 0, 2), between(s.BadgeWidth, 0, 2), between(s.BadgeHeight, 0, 2),
		between(s.BadgeX, -.1, .5), between(s.BadgeY, -.1, .5), between(s.BadgeOpacity, 0, 1), between(s.BadgeSaturation, 0, 2),
		between(s.LogoScale, 0, 2), between(s.LogoWidth, 0, 1), between(s.LogoHeight, 0, 1), between(s.DetailsScale, 0, 2),
		len(s.Details) <= 3, !slices.ContainsFunc(s.Details, func(f string) bool { return f != "genre" && f != "year" && f != "score" }),
	} {
		if !ok {
			return errors.New("invalid landscape composition settings")
		}
	}
	return nil
}

func between(v, lower, upper float64) bool { return v >= lower && v <= upper }

// Clone copies s so that neither shares the other's list.
func (s *Settings) Clone() *Settings {
	if s == nil {
		return nil
	}
	out := *s
	out.Details, out.BadgeFacts = slices.Clone(s.Details), slices.Clone(s.BadgeFacts)
	out.BadgeLabels = slices.Clone(s.BadgeLabels)
	return &out
}

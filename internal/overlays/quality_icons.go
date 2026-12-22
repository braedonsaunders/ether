package overlays

import (
	"bytes"
	"context"
	"embed"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
)

// Clean-room geometric vector emblems for quality marks.
//
//go:embed quality_icons/*.svg
var qualityIcons embed.FS

type qualityGlyphKey struct {
	icon   string
	height int
}

var qualityGlyphs = newPosterRasterCache[qualityGlyphKey](8<<20, func(glyph *image.Alpha) int64 {
	return int64(len(glyph.Pix))
})

func qualityIconName(tok string) string {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "4K", "UHD", "2160P":
		return "4k"
	case "1080P", "720P", "HD":
		return "hd"
	case "DV", "DOLBY VISION":
		return "dv"
	case "HDR", "HDR10", "HDR10+":
		return "hdr"
	case "ATMOS":
		return "atmos"
	case "DTS:X", "DTS":
		return "dtsx"
	case "REMUX":
		return "remux"
	case "IMAX":
		return "imax"
	default:
		return ""
	}
}

func loadQualityGlyph(ctx context.Context, tok string, height int) image.Image {
	icon := qualityIconName(tok)
	if icon == "" || height <= 0 || height > artwork.MaxRasterDimension {
		return nil
	}
	key := qualityGlyphKey{icon, height}
	qualityGlyphs.mu.Lock()
	defer qualityGlyphs.mu.Unlock()
	if glyph, ok := qualityGlyphs.items.Get(key); ok {
		return glyph
	}
	svg, err := qualityIcons.ReadFile("quality_icons/" + icon + ".svg")
	if err != nil {
		return nil
	}
	data, _, err := ratingIconRasterizer.Rasterize(ctx, "", svg, artwork.RasterOptions{Height: height, Format: "png"})
	if err != nil {
		return nil
	}
	decoded, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	glyph := image.NewAlpha(decoded.Bounds())
	draw.Draw(glyph, glyph.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
	qualityGlyphs.items.Add(key, glyph)
	return glyph
}

func qualityAccentColor(tok string) color.NRGBA {
	switch strings.ToUpper(strings.TrimSpace(tok)) {
	case "4K", "UHD", "2160P":
		return color.NRGBA{R: 239, G: 199, B: 108, A: 255}
	case "DV", "DOLBY VISION":
		return color.NRGBA{R: 184, G: 152, B: 255, A: 255}
	case "HDR", "HDR10", "HDR10+":
		return color.NRGBA{R: 248, G: 182, B: 70, A: 255}
	case "ATMOS":
		return color.NRGBA{R: 86, G: 194, B: 255, A: 255}
	case "DTS:X", "DTS":
		return color.NRGBA{R: 72, G: 212, B: 224, A: 255}
	case "REMUX":
		return color.NRGBA{R: 88, G: 218, B: 162, A: 255}
	case "IMAX":
		return color.NRGBA{R: 120, G: 175, B: 255, A: 255}
	case "1080P", "720P", "HD":
		return color.NRGBA{R: 206, G: 216, B: 230, A: 255}
	default:
		return color.NRGBA{R: 226, G: 232, B: 240, A: 255}
	}
}

func qualityEmblemParts(tok string) (primary, secondary string) {
	u := strings.ToUpper(strings.TrimSpace(tok))
	switch u {
	case "4K", "UHD", "2160P":
		return "4K", "UHD"
	case "1080P":
		return "1080p", "HD"
	case "720P":
		return "720p", "HD"
	case "DV", "DOLBY VISION":
		return "DV", "VISION"
	case "HDR10+":
		return "HDR", "10+"
	case "HDR10":
		return "HDR", "10"
	case "HDR":
		return "HDR", "PQ"
	case "ATMOS":
		return "DOLBY", "ATMOS"
	case "DTS:X":
		return "DTS:X", "AUDIO"
	case "REMUX":
		return "REMUX", "LOSSLESS"
	case "IMAX":
		return "IMAX", "LARGE"
	default:
		return u, ""
	}
}

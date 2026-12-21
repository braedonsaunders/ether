package identity

import (
	"image"
	"image/color"
	"image/draw"
	"math"

	xdraw "golang.org/x/image/draw"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/logotile"
)

// Channel tile shapes a Silo live card asks for. The Silo apps draw every
// Home card as a cropped poster (2:3) and the focused card as a cropped
// backdrop (16:9); a wide channel logo drawn that way loses its edges.
const (
	channelTilePoster   = "poster"
	channelTileBackdrop = "backdrop"
)

func validChannelTile(shape string) bool {
	return shape == channelTilePoster || shape == channelTileBackdrop
}

// channelTile centres a channel logo on a plate of the requested shape, so
// a client that crops to that shape shows the whole logo. The plate is the
// colour logotile picks for the logo (white or zinc-900).
func channelTile(data []byte, shape string, transform kitimages.RasterTransform) ([]byte, string, error) {
	src, err := kitimages.DecodeRaster(data)
	if err != nil {
		return nil, "", err
	}
	// Plate width:height, and the largest plate width served.
	ratioW, ratioH, maxWidth := 2.0, 3.0, 600
	if shape == channelTileBackdrop {
		ratioW, ratioH, maxWidth = 16, 9, 1280
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	// Bound the source edges before contrast scoring and resampling.
	if _, _, err := kitimages.CanvasSize(w, h, w, h, false); err != nil {
		return nil, "", err
	}
	maxHeight := int(float64(maxWidth) * ratioH / ratioW)
	if transform.Width > 0 {
		maxWidth = min(maxWidth, transform.Width)
	}
	if transform.Height > 0 {
		maxHeight = min(maxHeight, transform.Height)
	}

	// The logo spans at most 80% of the plate width and 45% of its height.
	natural := math.Ceil(max(float64(w)/(0.8*ratioW), float64(h)/(0.45*ratioH)))
	limit := min(float64(maxWidth)/ratioW, float64(maxHeight)/ratioH)
	units := min(natural, math.Floor(limit))
	if units < 1 {
		// A tiny request may not have room for even one exact ratio unit.
		units = limit
	}
	plateW := max(1, int(math.Round(units*ratioW)))
	plateH := max(1, int(math.Round(units*ratioH)))
	scale := min(1.0, 0.8*float64(plateW)/float64(w), 0.45*float64(plateH)/float64(h))
	logoW, logoH := max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))

	plate := color.RGBA{24, 24, 27, 255}
	if logotile.Decide(src).Background == logotile.Light {
		plate = color.RGBA{255, 255, 255, 255}
	}
	dst := image.NewRGBA(image.Rect(0, 0, plateW, plateH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: plate}, image.Point{}, draw.Src)
	x, y := (plateW-logoW)/2, (plateH-logoH)/2
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+logoW, y+logoH), src, b, xdraw.Over, nil)

	return kitimages.EncodeRaster(dst, transform.Format, transform.Quality)
}

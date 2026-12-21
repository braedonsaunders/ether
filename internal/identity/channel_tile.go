package identity

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"

	xdraw "golang.org/x/image/draw"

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
func channelTile(data []byte, shape string) ([]byte, string, error) {
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	// Plate width:height, and the largest plate width served.
	ratioW, ratioH, maxWidth := 2, 3, 600
	if shape == channelTileBackdrop {
		ratioW, ratioH, maxWidth = 16, 9, 1280
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, "", image.ErrFormat
	}
	// The logo spans at most 80% of the plate width and 45% of its height.
	plateW := max(w*5/4, h*20*ratioW/(9*ratioH))
	scale := 1.0
	if plateW > maxWidth {
		scale = float64(maxWidth) / float64(plateW)
		plateW = maxWidth
	}
	plateH := plateW * ratioH / ratioW
	logoW, logoH := max(1, int(float64(w)*scale)), max(1, int(float64(h)*scale))

	plate := color.RGBA{24, 24, 27, 255}
	if logotile.Decide(src).Background == logotile.Light {
		plate = color.RGBA{255, 255, 255, 255}
	}
	dst := image.NewRGBA(image.Rect(0, 0, plateW, plateH))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: plate}, image.Point{}, draw.Src)
	x, y := (plateW-logoW)/2, (plateH-logoH)/2
	xdraw.CatmullRom.Scale(dst, image.Rect(x, y, x+logoW, y+logoH), src, b, xdraw.Over, nil)

	var out bytes.Buffer
	if err := png.Encode(&out, dst); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/png", nil
}

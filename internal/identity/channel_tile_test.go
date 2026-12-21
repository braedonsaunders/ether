package identity

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

func encodedLogo(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A wide logo on a poster or backdrop plate keeps all of its pixels inside the
// plate, centred, with the plate's colour around it.
func TestChannelTileKeepsWideLogoWhole(t *testing.T) {
	logo := encodedLogo(t, 400, 100, color.RGBA{200, 0, 0, 255})
	for shape, ratio := range map[string]float64{channelTilePoster: 2.0 / 3, channelTileBackdrop: 16.0 / 9} {
		data, ct, err := channelTile(logo, shape, kitimages.RasterTransform{Format: "png"})
		if err != nil || ct != "image/png" {
			t.Fatalf("%s: channelTile = %q, %v", shape, ct, err)
		}
		out, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		b := out.Bounds()
		if got := float64(b.Dx()) / float64(b.Dy()); got < ratio*0.98 || got > ratio*1.02 {
			t.Errorf("%s: plate %dx%d, want ratio %.3f", shape, b.Dx(), b.Dy(), ratio)
		}
		if r, _, _, _ := out.At(b.Dx()/2, b.Dy()/2).RGBA(); r>>8 < 190 {
			t.Errorf("%s: centre is not the logo", shape)
		}
		if r, _, _, _ := out.At(1, 1).RGBA(); r>>8 > 60 && r>>8 < 250 {
			t.Errorf("%s: corner is neither plate colour", shape)
		}
		// The logo's full width fits: its left and right ends are logo, the
		// plate starts just beyond them.
		row := b.Dy() / 2
		inside := 0
		for x := range b.Dx() {
			if r, g, _, _ := out.At(x, row).RGBA(); r>>8 > 150 && g>>8 < 60 {
				inside++
			}
		}
		if inside == 0 || inside > b.Dx()*85/100 {
			t.Errorf("%s: logo spans %d of %d pixels", shape, inside, b.Dx())
		}
	}
}

func TestChannelTileRejectsUndecodableBytes(t *testing.T) {
	if _, _, err := channelTile([]byte("<svg/>"), channelTilePoster, kitimages.RasterTransform{Format: "png"}); err == nil {
		t.Fatal("want an error for bytes that are not a raster image")
	}
	if validChannelTile("square") || !validChannelTile(channelTilePoster) || !validChannelTile(channelTileBackdrop) {
		t.Fatal("validChannelTile")
	}
}

func TestChannelTileChecksRasterBudgetBeforeDecode(t *testing.T) {
	data := encodedLogo(t, 1, 1, color.RGBA{A: 255})
	// Change the IHDR dimensions while retaining the small image data.
	binary.BigEndian.PutUint32(data[16:20], 10_000)
	binary.BigEndian.PutUint32(data[20:24], 10_000)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	if _, _, err := channelTile(data, channelTilePoster, kitimages.RasterTransform{Format: "png"}); !errors.Is(err, kitimages.ErrDimensions) {
		t.Fatalf("oversized PNG: got %v, want the shared raster dimension error", err)
	}
}

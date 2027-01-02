package images

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
)

// A phone stores a photo as its sensor saw it and notes beside it how to turn it.
// The note is lost when the picture is drawn anew, so the turn is made then.
// The values are those of EXIF: 1 is upright, 2 to 4 are flips and the half turn,
// and from 5 on width and height change places.

// jpegTurn reads the note of a JPEG, 1 without one.
func jpegTurn(data []byte) int {
	if len(data) < 4 || data[0] != 0xff || data[1] != 0xd8 {
		return 1
	}
	for data = data[2:]; len(data) >= 4 && data[0] == 0xff; {
		if data[1] == 0xff { // padding
			data = data[1:]
			continue
		}
		size := int(binary.BigEndian.Uint16(data[2:])) + 2
		if data[1] == 0xda || size < 4 || size > len(data) { // the picture itself begins
			return 1
		}
		if tiff, ok := bytes.CutPrefix(data[4:size], []byte("Exif\x00\x00")); ok && data[1] == 0xe1 {
			return tiffTurn(tiff)
		}
		data = data[size:]
	}
	return 1
}

func tiffTurn(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if tiff[0] == 'I' {
		order = binary.LittleEndian
	}
	at := uint64(order.Uint32(tiff[4:]))
	if at+2 > uint64(len(tiff)) {
		return 1
	}
	fields := tiff[at+2:]
	for range order.Uint16(tiff[at:]) {
		if len(fields) < 12 {
			return 1
		}
		if order.Uint16(fields) == 0x0112 {
			if turn := int(order.Uint16(fields[8:])); turn >= 1 && turn <= 8 {
				return turn
			}
			return 1
		}
		fields = fields[12:]
	}
	return 1
}

// turned is src the way its note wants it.
func turned(src image.Image, turn int) image.Image {
	if turn <= 1 || turn > 8 {
		return src
	}
	from, ok := src.(*image.NRGBA)
	if !ok || from.Rect.Min != (image.Point{}) {
		from = image.NewNRGBA(image.Rectangle{Max: src.Bounds().Size()})
		draw.Draw(from, from.Rect, src, src.Bounds().Min, draw.Src)
	}
	w, h := from.Rect.Dx(), from.Rect.Dy()
	size := image.Pt(w, h)
	if turn >= 5 {
		size = image.Pt(h, w)
	}
	to := image.NewNRGBA(image.Rectangle{Max: size})
	for y := range size.Y {
		for x := range size.X {
			sx, sy := x, y
			if turn >= 5 {
				sx, sy = y, x
			}
			if turn == 2 || turn == 3 || turn == 7 || turn == 8 {
				sx = w - 1 - sx
			}
			if turn == 3 || turn == 4 || turn == 6 || turn == 7 {
				sy = h - 1 - sy
			}
			copy(to.Pix[to.PixOffset(x, y):][:4], from.Pix[from.PixOffset(sx, sy):][:4])
		}
	}
	return to
}

package images

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"testing"
)

// A photo comes out the way its phone held it, whatever is drawn from it.
func TestAPhotoIsDrawnUpright(t *testing.T) {
	// Upright it has 240 x 320 pixels and these colours top left, top right, bottom left and bottom right.
	corners := [4]color.RGBA{{R: 255, A: 255}, {G: 255, A: 255}, {B: 255, A: 255}, {R: 255, G: 255, B: 255, A: 255}}
	// Which of them the file has in its own corners. EXIF says it this way: with 6, for
	// instance, the first row is the right side of the picture and the first column its top.
	for turn, holds := range map[int][4]int{1: {0, 1, 2, 3}, 2: {1, 0, 3, 2}, 3: {3, 2, 1, 0}, 4: {2, 3, 0, 1},
		5: {0, 2, 1, 3}, 6: {1, 3, 0, 2}, 7: {3, 1, 2, 0}, 8: {2, 0, 3, 1}} {
		w, h := 120, 160
		if turn >= 5 {
			w, h = h, w
		}
		sensor := image.NewNRGBA(image.Rect(0, 0, 2*w, 2*h))
		for i, corner := range holds {
			draw.Draw(sensor, image.Rect(i%2*w, i/2*h, i%2*w+w, i/2*h+h), image.NewUniform(corners[corner]), image.Point{}, draw.Src)
		}
		var stored bytes.Buffer
		if err := jpeg.Encode(&stored, sensor, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		for _, order := range []binary.AppendByteOrder{binary.BigEndian, binary.LittleEndian} {
			data := withTurn(stored.Bytes(), turn, order)
			for _, tc := range []struct {
				ask  RasterTransform
				size image.Point
			}{
				{RasterTransform{Width: 120, Height: 120, Fit: true}, image.Pt(90, 120)},
				{RasterTransform{Width: 60, Fit: true}, image.Pt(60, 80)},
				{RasterTransform{Width: 48, Height: 80}, image.Pt(48, 80)},
				{RasterTransform{Width: 120, Height: 120, Fit: true, Cover: true}, image.Pt(120, 160)},
				{RasterTransform{Width: 4000, Fit: true, Normalize: true}, image.Pt(240, 320)},
				{RasterTransform{Width: 120, Fit: true, Format: "webp", Smooth: true}, image.Pt(120, 160)},
			} {
				t.Run(fmt.Sprint(turn, order, tc.ask), func(t *testing.T) {
					out, _, err := RasterVariant(context.Background(), nil, data, "image/jpeg", tc.ask)
					if err != nil {
						t.Fatal(err)
					}
					img, _, err := image.Decode(bytes.NewReader(out))
					if err != nil || img.Bounds().Size() != tc.size {
						t.Fatalf("size %v (%v), want %v", img.Bounds().Size(), err, tc.size)
					}
					for i, want := range corners {
						r, g, b, _ := img.At(tc.size.X*(1+i%2*2)/4, tc.size.Y*(1+i/2*2)/4).RGBA()
						if r>>15 != uint32(want.R)>>7 || g>>15 != uint32(want.G)>>7 || b>>15 != uint32(want.B)>>7 {
							t.Errorf("corner %d is %x %x %x, want %v", i, r>>8, g>>8, b>>8, want)
						}
					}
				})
			}
		}
	}
}

// A photo that already fits goes out as it is, with its note. A broken note is none.
func TestTheNoteOfAPhoto(t *testing.T) {
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, image.NewGray(image.Rect(0, 0, 40, 20)), nil); err != nil {
		t.Fatal(err)
	}
	photo := withTurn(plain.Bytes(), 6, binary.BigEndian)
	out, _, err := RasterVariant(context.Background(), nil, photo, "image/jpeg", RasterTransform{Width: 100, Height: 100, Fit: true})
	if err != nil || !bytes.Equal(out, photo) {
		t.Fatalf("a photo that fits was drawn anew (%v)", err)
	}
	for size := range photo {
		if turn := jpegTurn(photo[:size]); turn != 1 && turn != 6 {
			t.Fatalf("cut after %d bytes: %d", size, turn)
		}
	}
	for at := 2; at < 40; at++ {
		for _, b := range []byte{0, 1, 0x7f, 0xff} {
			broken := bytes.Clone(photo)
			broken[at] = b
			if turn := jpegTurn(broken); turn < 1 || turn > 8 {
				t.Fatalf("byte %d is %d: %d", at, b, turn)
			}
		}
	}
	if turn := jpegTurn(withTurn(plain.Bytes(), 9, binary.BigEndian)); turn != 1 {
		t.Fatalf("a turn that doesn't exist: %d", turn)
	}
}

// withTurn adds what a phone writes into a JPEG, with another note before it.
func withTurn(data []byte, turn int, order binary.AppendByteOrder) []byte {
	note := []byte("Exif\x00\x00MM\x00\x2a")
	if order == binary.AppendByteOrder(binary.LittleEndian) {
		note = []byte("Exif\x00\x00II\x2a\x00")
	}
	note = order.AppendUint32(note, 8)
	note = order.AppendUint16(note, 2)
	for _, field := range [][2]int{{0x0100, 40}, {0x0112, turn}} {
		note = order.AppendUint16(note, uint16(field[0]))
		note = order.AppendUint16(note, 3)
		note = order.AppendUint32(note, 1)
		note = order.AppendUint16(note, uint16(field[1]))
		note = append(note, 0, 0)
	}
	out := append([]byte{}, data[:2]...)
	out = binary.BigEndian.AppendUint16(append(out, 0xff, 0xe1), uint16(len(note)+2))
	return append(append(out, note...), data[2:]...)
}

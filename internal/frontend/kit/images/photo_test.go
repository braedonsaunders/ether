package images

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func TestPhotoPreviewTurnsPicturesUpright(t *testing.T) {
	// Each corner of the upright picture has its own colour. EXIF names the
	// turn that brings the stored pixels back to it.
	red, green, blue, white := color.RGBA{R: 255, A: 255}, color.RGBA{G: 255, A: 255}, color.RGBA{B: 255, A: 255}, color.RGBA{R: 255, G: 255, B: 255, A: 255}
	for orientation, corners := range map[int][4]color.RGBA{ // stored top-left, top-right, bottom-left, bottom-right
		0: {red, green, blue, white}, 1: {red, green, blue, white},
		2: {green, red, white, blue}, 3: {white, blue, green, red}, 4: {blue, white, red, green},
		5: {red, blue, green, white}, 6: {green, white, red, blue}, 7: {white, green, blue, red}, 8: {blue, red, white, green},
	} {
		width, height := 160, 80
		if orientation >= 5 {
			width, height = height, width
		}
		stored := image.NewRGBA(image.Rect(0, 0, width, height))
		for y := range height {
			for x := range width {
				stored.SetRGBA(x, y, corners[y*2/height*2+x*2/width])
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, stored, &jpeg.Options{Quality: 95}); err != nil {
			t.Fatal(err)
		}
		data := buf.Bytes()
		if orientation > 0 {
			exif := append([]byte("Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00"), byte(orientation), 0, 0, 0, 0, 0, 0, 0)
			data = append(append([]byte{0xff, 0xd8, 0xff, 0xe1, 0, byte(len(exif) + 2)}, exif...), data[2:]...)
		}
		out, err := PhotoPreview(data, 80)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		if img.Bounds().Dx() != 80 || img.Bounds().Dy() != 40 {
			t.Errorf("orientation %d renders %v, want 80x40", orientation, img.Bounds())
			continue
		}
		for i, want := range [4]color.RGBA{red, green, blue, white} {
			r, g, b, _ := img.At(10+i%2*60, 8+i/2*24).RGBA()
			if (r > 0x8000) != (want.R > 0) || (g > 0x8000) != (want.G > 0) || (b > 0x8000) != (want.B > 0) {
				t.Errorf("orientation %d corner %d is %d,%d,%d, want %v", orientation, i, r>>8, g>>8, b>>8, want)
			}
		}
	}
}

func TestPhotoPreviewRejectsDamagedAndOversizedPictures(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	if _, err := PhotoPreview(data[:len(data)/2], 80); err == nil {
		t.Error("a truncated picture rendered")
	}
	at := bytes.Index(data, []byte{0xff, 0xc0})
	copy(data[at+5:], []byte{0x7f, 0xff, 0x7f, 0xff})
	if _, err := PhotoPreview(data, 80); err == nil {
		t.Error("a gigapixel picture was decoded")
	}
	for end := range 40 {
		jpegOrientation(append([]byte("\xff\xd8\xff\xe1\x00\x28Exif\x00\x00MM\x00\x2a\xff\xff\xff\xff"), make([]byte, end)...))
	}
}

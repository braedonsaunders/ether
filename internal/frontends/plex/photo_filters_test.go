package plex

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http/httptest"
	"testing"
)

// Plex Web and Tautulli write light text over artwork they asked to be dimmed.
func TestPhotoTranscodeDimsArtwork(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	src := image.NewRGBA(image.Rect(0, 0, 64, 36))
	draw.Draw(src, src.Bounds(), image.NewUniform(color.RGBA{200, 200, 200, 255}), image.Point{}, draw.Src)
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, src, nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		data       []byte
		want       uint32 // zero expects the source bytes back
	}{
		{"Tautulli", "/photo/:/transcode?opacity=40&background=282828&blur=3", plain.Bytes(), 104},
		{"dimmed only", "/photo/:/transcode?opacity=50&background=000000", plain.Bytes(), 100},
		{"full opacity", "/photo/:/transcode?opacity=100&background=000000", plain.Bytes(), 0},
		{"no background", "/photo/:/transcode?opacity=40", plain.Bytes(), 0},
		{"original artwork", "/library/metadata/1/art/1?opacity=40&background=282828", plain.Bytes(), 0},
		{"unknown format", "/photo/:/transcode?opacity=40&background=282828", []byte("not a picture"), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.path, nil)
			out, _, err := f.srv.transformPhoto(r, tc.data, "image/jpeg")
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == 0 {
				if !bytes.Equal(out, tc.data) {
					t.Error("the picture was changed")
				}
				return
			}
			img, err := jpeg.Decode(bytes.NewReader(out))
			if err != nil {
				t.Fatal(err)
			}
			_, green, _, _ := img.At(32, 18).RGBA()
			if green >>= 8; green < tc.want-4 || green > tc.want+4 {
				t.Errorf("brightness %d, want about %d", green, tc.want)
			}
		})
	}
}

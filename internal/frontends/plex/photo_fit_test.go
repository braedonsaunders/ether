package plex

import (
	"net/http/httptest"
	"strconv"
	"testing"

	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

// #2213: a poster under 500 px is painted at 500 and scaled down, or the
// smallest badge sizes take a larger share of it.
func TestOnlyWidePostersArePaintedAtTheirOwnSize(t *testing.T) {
	for width, want := range map[int]int{165: 500, 250: 500, 499: 500, 500: 500, 750: 750, 2666: 2666, 2667: 500} {
		r := httptest.NewRequest("GET", "/photo/:/transcode?width="+strconv.Itoa(width), nil)
		if got := kitimages.PortraitCanvasWidth(portraitPhotoCanvas(r), 500); got != want {
			t.Errorf("width %d: canvas %d, want %d", width, got, want)
		}
	}
}

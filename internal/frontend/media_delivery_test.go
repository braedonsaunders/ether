package frontend

import (
	"net/http/httptest"
	"testing"
)

type startOfFilm struct {
	Playback
	bytes, starts int
}

func (p *startOfFilm) TrackEncodedDelivery(string) (func(int), func()) {
	return func(n int) { p.bytes += n }, func() {}
}
func (p *startOfFilm) TrackStartupSegment(string) func() { return func() { p.starts++ } }

// A converted film that is one long response has no pieces. Its start has reached the
// player with the first bytes after the header, and that is said once.
func TestOneLongResponseDeliversItsStart(t *testing.T) {
	p := &startOfFilm{}
	w, finish := TrackEncodedStream(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), p, "play")
	defer finish()
	for n, want := range []int{0, 1, 1, 1} {
		if _, err := w.Write(make([]byte, startupStreamBytes*2/3)); err != nil {
			t.Fatal(err)
		}
		if p.starts != want {
			t.Fatalf("start told %d times after %d bytes, want %d", p.starts, p.bytes, want)
		}
		if p.bytes != (n+1)*(startupStreamBytes*2/3) {
			t.Fatalf("%d bytes counted", p.bytes)
		}
	}
}

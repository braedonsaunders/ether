package app

import (
	"testing"
	"time"
)

// An app that has the whole playlist skips by asking for a later or an earlier
// piece. The server it asks does not convert the film itself.
func TestConvertedFilmSkips(t *testing.T) {
	f := newConvertedFilm(t, pairOptions{})
	// A second converting server, for the loss at the end.
	second, killSecond := startConverter(t, f.a, f.pair)
	kills := map[string]func(){f.converter: f.kill, second: killSecond}
	last := len(f.segments) - 1
	converting := func() (node string) {
		t.Helper()
		if err := f.a.db.QueryRowContext(t.Context(), `SELECT node FROM placement_sessions WHERE retired=0`).Scan(&node); err != nil || kills[node] == nil {
			t.Fatalf("the film is not converted on a converting server: %q %v", node, err)
		}
		return node
	}
	f.at(3) // one piece passed over
	f.play()
	f.at(last - 4) // far ahead
	f.play()
	f.at(6) // back to one that was passed over
	f.play()
	f.at(1) // back to one that was watched
	f.at(last)

	// fMP4 is delivered by another path.
	f.over(f.stop)
	stop := f.open("mp4", 0)
	f.play()
	f.at(last - 4)
	f.at(3)
	f.over(stop)

	// Continue watching: the first piece asked for is in the middle.
	stop = f.open("ts", 30*time.Second)
	defer stop()
	f.at(last / 2)
	f.play()
	lost := converting()
	f.at(2)
	f.at(last)

	// The viewer was handed the last piece, and the server converting is lost.
	// Another one takes the film over.
	kills[lost]()
	f.at(4) // passed over before the loss: made anew
	f.play()
	f.at(last / 2) // delivered before the loss: the door kept it
	f.at(last)
	if converting() == lost {
		t.Fatal("the film is still on the lost server")
	}
}

package livetv

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/transcode"
)

// The reader of a copied channel runs ahead by whole pieces, but by no more of them than
// the lists behind ffmpeg name. With close full pictures it stops at the 4 s it always had.
func TestTheReaderOfACopyStopsBeforeTheListsAreFull(t *testing.T) {
	const lead = 12500 * time.Millisecond
	for _, tc := range []struct {
		gop    int // pictures, 25 a second
		ahead  time.Duration
		pieces int
	}{{3, 4 * time.Second, 34}, {6, 7680 * time.Millisecond, 32}, {13, lead, 24}, {25, lead, 12}, {40, lead, 7}, {50, lead, 6}, {100, lead, 3}, {250, lead, 1}} {
		gen := &tsGen{cc: map[int]byte{}, gop: tc.gop, dts: 900000}
		tap, feed := keyStartTap()
		feed(gen.psi())
		for gen.frame < 1000 {
			feed(gen.next())
		}
		g := &inputGrant{steady: true, reserve: 12 * time.Second}
		g.handOver.Store(int64(lead))
		end := tap.paceLocked(&tapReader{g: g, pace: &tapPace{}}, 0)
		ahead := time.Duration(tap.clockAtLocked(end)-tap.clockAtLocked(0)) * time.Second / tsClockHz
		if ahead < tc.ahead-300*time.Millisecond || ahead > tc.ahead+300*time.Millisecond {
			t.Errorf("a full picture every %d: %v ahead, want %v", tc.gop, ahead, tc.ahead)
		}
		pieces := -1 // each ends at the next full picture
		for _, m := range tap.marks {
			if m.key && m.off < end {
				pieces++
			}
		}
		if pieces > tc.pieces {
			t.Errorf("a full picture every %d: %d pieces at once, want at most %d", tc.gop, pieces, tc.pieces)
		}
		// One that waited a little less than tapPaceStarved gets that much more at once.
		late := tap.paceLocked(&tapReader{g: g, pace: &tapPace{anchored: true, clock: tap.clockAtLocked(0), wall: time.Now().Add(-900 * time.Millisecond)}}, 0)
		if n := int(tap.fullPicturesLocked(0, late)) - 1; n >= transcode.LiveOpeningList {
			t.Errorf("a full picture every %d: %d pieces at once for a reader that is late, the lists name %d", tc.gop, n, transcode.LiveOpeningList)
		}
		tap.active[&tapReader{g: g}] = struct{}{}
		if n := tap.wholePieces(g, 100*time.Millisecond); n > max(pieces, 0) {
			t.Errorf("a full picture every %d: %d pieces promised, %d there", tc.gop, n, pieces)
		}
	}
}

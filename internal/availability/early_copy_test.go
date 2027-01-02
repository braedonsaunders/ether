package availability

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A service had the season long before its broadcast, one group posted it then, and nobody
// again. The episode shows when its day begins, not a week after it.
func TestACopyFromLongBeforeCountsOnTheDay(t *testing.T) {
	x := newEpisodeServer(t, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))
	x.season(1, "Harbour Quarry", 7, x.at("2026-12-27"), x.at("2027-01-03"))
	x.post("Harbour.Quarry.S07E01.1080p.WEB.H264-ORRIN") // 37 days ahead
	x.until("2026-11-20 13:00")
	if x.sees(1, 7, 1) {
		t.Error("shown 37 days ahead for one copy that nothing speaks for")
	}
	x.now = x.at("2026-12-26 12:00")
	x.until("2026-12-27 04:50")
	if x.sees(1, 7, 1) {
		t.Error("shown before its day")
	}
	title, err := x.cat.CachedTitle(t.Context(), core.EpisodeKey(1, 7, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := x.plays(title); err == nil {
		t.Errorf("%q plays before the day", got)
	}
	x.until("2026-12-27 05:10")
	if !x.sees(1, 7, 1) {
		t.Error("its day has begun, and it is still hidden")
	}
	if got, err := x.plays(title); err != nil {
		t.Errorf("on its day it doesn't play: %q, %v", got, err)
	}
}

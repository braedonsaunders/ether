package transcode

import (
	"slices"
	"testing"
	"time"
)

// A live output cuts eighths and halves of a segment until a browser has what it waits
// for, one segment and three seconds, and never makes it wait for the rest of a whole one.
func TestALiveOutputCutsShortUntilABrowserMayOpen(t *testing.T) {
	f := RawFormat{FPSNum: 50, FPSDen: 1}
	var cuts []time.Duration
	for n := range int64(12) {
		start, frames := continuousSegmentFrames(f, 2*time.Second, true, n)
		if n > 0 && time.Duration(start)*20*time.Millisecond != cuts[n-1] {
			t.Fatalf("piece %d starts at frame %d, the one before ended at %s", n, start, cuts[n-1])
		}
		cuts = append(cuts, time.Duration(start+frames)*20*time.Millisecond)
	}
	want := []time.Duration{240, 500, 740, 1000, 2000, 3000, 4000, 5000, 6000, 8000, 10000, 12000}
	for i := range want {
		want[i] *= time.Millisecond
	}
	if !slices.Equal(cuts, want) {
		t.Fatalf("cuts at %v, want %v", cuts, want)
	}
}

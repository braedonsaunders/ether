package livetv

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An Apple player gets its address once a whole target is there. Everybody else gets it
// with the first segment.
func TestApplesFirstPlaylistOfAConvertedChannelHoldsATarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		apple bool
		want  time.Duration
	}{{"everybody else", false, 500 * time.Millisecond}, {"Apple's player", true, 2 * time.Second}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := smallBroadcastFormat()
				planner := elementBroadcastPlanner{broadcastPlan{id: "programme", programme: true, start: time.Now().Add(-time.Minute), end: time.Now().Add(time.Hour), open: coldHoldOpen(f, 90, 0)}, broadcastPlan{id: "after", start: time.Now().Add(time.Hour)}}
				b, err := newBroadcast(t.Context(), &tuneStartupRunner{segment: 2 * time.Second}, planner, f)
				if err != nil {
					t.Fatal(err)
				}
				defer b.close()
				b.segment = 2 * time.Second
				if _, err = b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
					t.Fatal(err)
				}
				b.start()
				lease := &broadcastLease{broadcast: b, rendition: "main"}
				if err := awaitBroadcastCushion(t.Context(), lease, true, tc.apple, 1); err != nil {
					t.Fatal(err)
				}
				index, err := lease.renditionOutput(false)
				if err != nil {
					t.Fatal(err)
				}
				var held time.Duration
				for _, seg := range index.Since(-1, 0) {
					held += seg.Duration
				}
				if held < tc.want || !tc.apple && held >= 2*time.Second {
					t.Fatalf("the first playlist holds %s, want %s", held, tc.want)
				}
			})
		})
	}
}

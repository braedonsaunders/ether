package livetv

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A browser polls once per segment and consumes at normal speed. Check
// the reserve just before each refresh, including the short opening cuts.
func TestConvertedBrowserFirstTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := smallBroadcastFormat()
		const segment = 2 * time.Second
		b, err := newBroadcast(t.Context(), &tuneStartupRunner{segment: segment}, elementBroadcastPlanner{
			broadcastPlan{id: "programme", programme: true, start: time.Now().Add(-time.Minute), end: time.Now().Add(time.Hour), open: coldHoldOpen(f, 90, 0)},
			broadcastPlan{id: "after", start: time.Now().Add(time.Hour)},
		}, f)
		if err != nil {
			t.Fatal(err)
		}
		defer b.close()
		b.segment = segment
		if _, err = b.addRendition(t.Context(), "main", core.Decision{}); err != nil {
			t.Fatal(err)
		}
		lease := &broadcastLease{broadcast: b, rendition: "main"}
		b.start()
		if err = awaitBroadcastCushion(t.Context(), lease, true, false, browserOpeningSegments); err != nil {
			t.Fatal(err)
		}
		index, err := lease.renditionOutput(false)
		if err != nil {
			t.Fatal(err)
		}
		var held time.Duration
		last := int64(-1)
		for elapsed := time.Duration(0); elapsed < 10*time.Second; elapsed += segment {
			for _, piece := range index.Since(last, 0) {
				held += piece.Duration
				last = piece.Seq
			}
			if held <= segment {
				t.Fatalf("only %s held at %s before the next %s poll", held, elapsed, segment)
			}
			time.Sleep(segment)
			held -= segment
		}
	})
}

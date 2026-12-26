package plex

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// While a Home waits for the rows it lacks, it doesn't count as somebody who waits: they may
// be made by work that stands back for that.
func TestHomeThatWaitsForItsRowsDoesNotCount(t *testing.T) {
	left, back := 0, 0
	over := make(chan time.Time, 1)
	over <- time.Time{}
	ctx := frontend.WithWaitingCount(t.Context(), func() func() { left++; return func() { back++ } })
	if homeRowsReady(ctx, &homeWork{}, time.Hour, over) || left != 1 || back != 1 {
		t.Errorf("left the count %d times and came back %d times", left, back)
	}
}

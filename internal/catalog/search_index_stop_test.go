package catalog

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// countedContext ends after it was asked a number of times.
type countedContext struct {
	context.Context
	left int
}

func (c *countedContext) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

// The index of all titles is made in memory for many seconds without a word to the
// database. A server that stops waited for its end, longer than Docker waits.
func TestTheTitleIndexEndsWithTheServer(t *testing.T) {
	var records []*searchRecord
	for i := range 2000 {
		records = append(records, &searchRecord{key: int64(i + 1), pop: float64(i), names: []string{fmt.Sprintf("Quiet Harbour %d", i)}})
	}
	for _, asked := range []int{0, 3, 12} {
		if ix, err := buildTitleSnapshot(&countedContext{t.Context(), asked}, records, false); !errors.Is(err, context.Canceled) || ix != nil {
			t.Errorf("ended after %d questions: %v", asked, err)
		}
	}
	if ix, err := buildTitleSnapshot(t.Context(), records, false); err != nil || len(ix.keys) != len(records) {
		t.Errorf("the whole one: %v", err)
	}

	c := newChunkTestCatalog(t)
	upsertGenreMovies(t, t.Context(), c, 10)
	c.Close()
	done := make(chan struct{})
	c.background.Add() // as begun just before the end
	c.rebuildSearchIndex(1, done)
	if <-done; c.searchIx.ix.Load() != nil {
		t.Error("an index was made after the end")
	}
}

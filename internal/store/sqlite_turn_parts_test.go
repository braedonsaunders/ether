package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"
)

// A turn ends with the part in which its time is up, however large the last ones
// let it be, and what it took, its commit included, sizes the next.
func TestTurnInPartsEndsWhenItsTimeIsUp(t *testing.T) {
	const ceiling = 8000
	now := time.Unix(1_000_000, 0)
	var each, commit time.Duration // what a part and the commit take
	pace := SQLiteTurnPace{now: func() time.Time { return now }}
	turn := func(left int) (parts []int, done bool) {
		t.Helper()
		done, err := pace.Parts(ceiling, func(_ context.Context, _ *sql.Tx, rows int) (bool, error) {
			now = now.Add(each)
			parts = append(parts, rows)
			left -= rows
			return left <= 0, nil
		})(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(commit)
		pace.Committed()
		return parts, done
	}
	sum := func(parts []int) (rows int) {
		for _, n := range parts {
			rows += n
		}
		return rows
	}
	const plenty = 1 << 30
	// A quick disk: the turns grow to the ceiling, each in all its parts.
	var last []int
	for range 40 {
		last, _ = turn(plenty)
	}
	if sum(last) != ceiling || len(last) != turnParts {
		t.Fatalf("on a quick disk a turn writes %v, want %d rows in %d parts", last, ceiling, turnParts)
	}
	// Something else begins to use the disk: a part takes as long as the turn may.
	each = 4 * chunkTarget
	if last, _ = turn(plenty); !slices.Equal(last, []int{ceiling / turnParts}) {
		t.Fatalf("on a disk that is suddenly slow a turn writes %v, want one part of %d", last, ceiling/turnParts)
	}
	if last, _ = turn(plenty); sum(last) > ceiling/turnParts/4 {
		t.Fatalf("the turn after it writes %v rows", last)
	}
	// It recovers.
	each = 0
	for range 40 {
		last, _ = turn(plenty)
	}
	if sum(last) != ceiling {
		t.Fatalf("on a quick disk again a turn writes %v", last)
	}
	// The commit alone is slow.
	commit = 10 * chunkTarget
	turn(plenty)
	if last, _ = turn(plenty); sum(last) > ceiling/10 {
		t.Fatalf("after a slow commit a turn writes %v rows", last)
	}
	// The end of the rows ends the turn.
	commit = 0
	for range 40 {
		turn(plenty)
	}
	if last, done := turn(ceiling/turnParts + 1); !done || len(last) != 2 {
		t.Fatalf("the last turn writes %v, done %t", last, done)
	}
}

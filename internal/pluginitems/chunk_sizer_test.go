package pluginitems

import (
	"slices"
	"testing"
	"time"
)

func TestChunkSizeFollowsWhatShrinkingSaves(t *testing.T) {
	const ms = time.Millisecond
	type cost struct{ fixed, each time.Duration }
	newItems := cost{30 * ms, ms / 2}
	unchanged := cost{ms, 5 * time.Microsecond}
	for _, row := range []struct {
		name   string
		costs  []cost
		lo, hi int
	}{
		{"fixed cost", []cost{newItems}, 8, 8},
		{"higher fixed cost", []cost{{60 * ms, ms}}, 8, 8},
		{"slow items", []cost{{0, 10 * ms}}, 2, 2},
		{"very slow items", []cost{{0, 60 * ms}}, 1, 1},
		{"fixed and per-item cost", []cost{{20 * ms, 5 * ms}}, 2, 3},
		{"unchanged items", []cost{unchanged}, upsertChunkSize, upsertChunkSize},
		{"new items after unchanged items", []cost{unchanged, newItems}, 8, 8},
		{"unchanged items after new items", []cost{newItems, unchanged}, upsertChunkSize, upsertChunkSize},
		{"items get slower", []cost{newItems, {0, 25 * ms}}, 1, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			chunk := chunkSizer{size: upsertChunkFirst}
			note := func(c cost) {
				chunk.next(chunk.size, c.fixed+time.Duration(chunk.size)*c.each)
			}
			for _, c := range row.costs {
				for range 10 {
					note(c)
				}
			}
			for range 3 {
				if chunk.size < row.lo || chunk.size > row.hi {
					t.Fatalf("chunk size %d, want %d to %d", chunk.size, row.lo, row.hi)
				}
				note(row.costs[len(row.costs)-1])
			}
		})
	}
}

func TestChunkBudgetOverridesTheLearnedFloor(t *testing.T) {
	s, _ := openTestService(t, Options{})
	var attempts [][2]int
	err := s.writeChunks(t.Context(), 21, func(start, end int) (time.Duration, error) {
		attempts = append(attempts, [2]int{start, end})
		switch len(attempts) {
		case 1, 2:
			return 34 * time.Millisecond, nil
		case 3:
			return 0, errWriteChunkBudget
		default:
			return time.Duration(end-start) * 10 * time.Millisecond, nil
		}
	})
	want := [][2]int{{0, 8}, {8, 13}, {13, 21}, {13, 17}, {17, 19}, {19, 21}}
	if err != nil || !slices.Equal(attempts, want) {
		t.Fatalf("chunks %v, err %v, want %v", attempts, err, want)
	}
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"
)

// Ten steps of one length and three short ones: the short ones are soon done, the long ones
// two at a time in their order, and the last one alone. A step that fails or that has to
// wait for another keeps nobody from going on.
func TestLongStepsOfAnUpgradeGoInTheirOrder(t *testing.T) {
	regMu.Lock()
	saved := onlinePlaces
	onlinePlaces = map[string]int{"soon": OnlineSoon, "broken": OnlineSoon, "late": OnlineLate, "nobody_misses": OnlineLast, "nobody_misses_either": OnlineLast}
	regMu.Unlock()
	t.Cleanup(func() { regMu.Lock(); onlinePlaces = saved; regMu.Unlock() })
	db, err := OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const long = 3 * onlineShortTurns
	left := map[string]int{"late/1": long, "common_a/1": long + 40, "soon/1": long, "common_b/1": long, "nobody_misses/1": long, "nobody_misses_either/1": 3, "short/1": 5}
	var ended, order []string
	for key := range left {
		order = append(order, key)
	}
	slices.Sort(order) // as they come, not as they should go
	for _, key := range append(order, "broken/1") {
		submitOnlineTurn(db, onlineUpgradeWork+" "+key, func(context.Context, *sql.DB) (bool, error) {
			if key == "broken/1" {
				return false, errors.New("the disk is full")
			}
			if left[key]--; left[key] > 0 {
				return false, nil
			}
			ended = append(ended, key)
			return true, nil
		})
	}
	w := onlineWorkOf(db)
	now := time.Now()
	turns := map[string]int{}
	for len(ended) < len(left) {
		key, step, _ := w.take(now, false)
		if step == nil {
			t.Fatalf("nothing goes on after %v", ended)
		}
		turns[key]++
		busy := 0
		for name, n := range left {
			if used := turns[onlineUpgradeWork+" "+name]; used > onlineShortTurns && n > 0 {
				busy++
			}
		}
		if busy > onlineLongTogether {
			t.Fatalf("%d long steps go on together: %v", busy, turns)
		}
		done, err := step(t.Context(), db)
		w.finish(key, done, err)
		now = now.Add(time.Millisecond)
	}
	want := []string{"short/1", "soon/1", "common_a/1", "common_b/1", "late/1", "nobody_misses/1", "nobody_misses_either/1"}
	if !slices.Equal(ended, want) {
		t.Errorf("ended in the order %v, want %v", ended, want)
	}
	if n := turns[onlineUpgradeWork+" broken/1"]; n > 10 {
		t.Errorf("the one that fails had %d turns", n)
	}
	if again := w.turns; len(again) > 1 {
		t.Errorf("turns are kept of what is done: %v", again)
	}
}

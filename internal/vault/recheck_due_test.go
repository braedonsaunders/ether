package vault

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every account called a kept copy missing. It is looked at again a day and a week
// later, and then no more while it stays dead.
func TestADeadCopyIsLookedAtTwiceMore(t *testing.T) {
	run := newRecheckRun(t)
	whole := map[Key]bool{}
	looks, passed := map[Key]int{}, map[Key]int{}
	run.r.Look = func(ctx context.Context, rec *Record) (bool, error) {
		if !core.IsBackgroundCheck(ctx) {
			t.Error("a look is background work")
		}
		looks[rec.Key]++
		return whole[rec.Key], nil
	}
	run.r.Passed = func(_ context.Context, k Key) { passed[k]++ }
	start := run.now
	run.add("gone", "S2", 1)
	run.add("back", PlaybackScopePrefix+"S2", 1) // seen while it played
	run.add("old", "S2", 1)
	if _, err := run.db.ExecContext(t.Context(), `UPDATE vault_releases SET health_at=? WHERE key=?`, start.Add(-90*day).Unix(), run.keys["old"]); err != nil {
		t.Fatal(err)
	}
	expect := func(after time.Duration, gone, back int) {
		t.Helper()
		run.now = start.Add(after)
		run.skipPace()
		run.expect("the walk", run.walk(), "idle")
		if looks[run.keys["gone"]] != gone || looks[run.keys["back"]] != back || looks[run.keys["old"]] != 0 {
			t.Fatalf("after %s: %d looks at the dead copy, %d at the other, %d at the old one; want %d, %d, 0",
				after, looks[run.keys["gone"]], looks[run.keys["back"]], looks[run.keys["old"]], gone, back)
		}
	}
	expect(0, 0, 0)
	if wait := run.r.untilLook(t.Context()); wait != day {
		t.Fatalf("the next look is in %s, want a day", wait)
	}
	expect(23*time.Hour, 0, 0)
	expect(24*time.Hour, 1, 1)
	run.expect("the dead copy", run.state("gone"), "2/S2")
	whole[run.keys["back"]] = true // the fault is over
	expect(3*day, 1, 1)
	expect(7*day, 2, 2)
	run.expect("the copy that is back", run.state("back"), "1/")
	if passed[run.keys["back"]] != 1 || passed[run.keys["gone"]] != 0 {
		t.Fatalf("passed: %v", passed)
	}
	for after := 8 * day; after < 40*day; after += day {
		expect(after, 2, 2)
	}
	// Found missing by hand once more: that is no new fault, the count stays.
	if err := MarkChecked(t.Context(), run.lib, run.keys["gone"], HealthDead, "S2"); err != nil {
		t.Fatal(err)
	}
	expect(50*day, 2, 2)
	// Whole and lost again: two looks more.
	for _, h := range []Health{HealthOK, HealthDead} {
		if err := MarkChecked(t.Context(), run.lib, run.keys["gone"], h, "S2"); err != nil {
			t.Fatal(err)
		}
	}
	expect(51*day, 3, 2)
	expect(58*day, 4, 2)
	expect(70*day, 4, 2)
}

// A look the accounts do not answer is no look, and it does not hold up the walk.
func TestALookWithoutAnAnswerDoesNotCount(t *testing.T) {
	run := newRecheckRun(t)
	looks := 0
	run.r.Look = func(context.Context, *Record) (bool, error) {
		looks++
		return false, core.ErrSourceUnavailable
	}
	run.add("gone", "S2", 1)
	run.now = run.now.Add(day)
	for want := 1; want <= 4; want++ {
		run.expect("the walk", run.walk(), "idle")
		if looks != want {
			t.Fatalf("%d looks, want %d", looks, want)
		}
		if wait := run.r.untilLook(t.Context()); wait != time.Hour {
			t.Fatalf("the next look is in %s, want an hour", wait)
		}
		run.now = run.now.Add(time.Hour)
	}
}

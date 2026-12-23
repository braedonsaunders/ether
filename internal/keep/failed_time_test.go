package keep

import (
	"slices"
	"testing"
)

// TestFailedReadingTimeUp: the time for a reading's requests runs out at the
// first torrent it asks about, every time. That one had its turn. The others
// were not asked: they keep their place, and none is given up before it was
// asked twice, a day apart.
func TestFailedReadingTimeUp(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(3)
	w.healthy(4, 7, items)
	var asked []string
	for reading := 1; reading <= 9; reading++ {
		l, over := whole(items), false
		l.Over = func() bool { return over }
		l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
			asked, over = append(asked, id), true
			return nil
		}
		w.next(l)
		w.restart()
		for i, k := range keeps {
			want := "ready"
			if reading >= 7+i { // asked in readings 1, 4 and 7, or one or two later
				want = "needs-you/failed-on-account"
			}
			if got := w.state(k); got != want {
				t.Errorf("reading %d: title %d is %s, want %s", reading, i+1, got, want)
			}
		}
	}
	if want := []string{"new01", "new02", "new03", "new01", "new02", "new03", "new01", "new02", "new03"}; !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

// TestFailedReadingTimeUsedUp: the list alone took all the time, so nothing
// was asked and nothing is given up.
func TestFailedReadingTimeUsedUp(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(1)
	for range 8 {
		l := whole(items)
		l.Over = func() bool { return true }
		l.CopyFacts = func(string, string, []BoundFile) []CopyFact {
			t.Error("asked after the end")
			return nil
		}
		w.next(l)
	}
	if got := w.state(keeps[0]); got != "ready" {
		t.Error(got)
	}
}

// TestFailedCopyNotAsked: an item that no question reached keeps its turn, and
// so do those after it. Its title waits, however long that lasts.
func TestFailedCopyNotAsked(t *testing.T) {
	w, _ := newListWorld(t)
	keeps, items := w.oldFailures(2)
	for reading := range 8 {
		l, over := whole(items), false
		l.Over = func() bool { return over }
		l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
			if id != "new01" {
				t.Errorf("reading %d asked %s", reading+1, id)
			}
			over = true
			return NotAsked
		}
		w.next(l)
		for i, k := range keeps {
			if got := w.state(k); got != "ready" {
				t.Errorf("reading %d: title %d is %s", reading+1, i+1, got)
			}
		}
	}
	var n int
	check(t, w.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_copy_turns`).Scan(&n))
	if n != 0 {
		t.Errorf("%d turns stored", n)
	}
}

// TestMissingReadingOver: nor is a missing item looked up once the reading is
// over.
func TestMissingReadingOver(t *testing.T) {
	w, _ := newListWorld(t)
	_, _ = w.oldFailures(3)
	l, asked := whole(nil), 0
	l.CanMiss = false
	l.Over = func() bool { return asked > 0 }
	l.CheckMissing = func(string, string) RouteStatus { asked++; return "" }
	w.next(l)
	if asked != 1 {
		t.Errorf("%d lookups", asked)
	}
}

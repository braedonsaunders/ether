package keep

import (
	"fmt"
	"testing"
)

// confirmed marks the recorded copies as ones that failed long ago.
func (w *readyWorld) confirmed(where string) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), `UPDATE keep_routes SET status='failed',first_failed_at=seen_at+1 WHERE `+where))
}

// TestFailedTurnsKept: the turns outlast the server. Copies known to have
// failed, beside items that never have the file, are all asked for in as many
// readings as it takes at 16 in each, though it starts again after every one.
func TestFailedTurnsKept(t *testing.T) {
	for n, readings := range map[int]int{41: 3, 100: 7} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, restarts=%v", n, restart), func(t *testing.T) {
				w, _ := newListWorld(t)
				_, items := w.oldFailures(n)
				w.confirmed("1=1")
				for sweep := range 2 {
					asked := map[string]bool{}
					for reading := range readings {
						l := whole(items)
						got := 0
						l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
							got++
							asked[id] = true
							return []CopyFact{CopyLacks}
						}
						w.next(l)
						if got != maxMissingChecks {
							t.Errorf("sweep %d, reading %d asked for %d copies", sweep, reading+1, got)
						}
						if restart {
							w.restart()
						}
					}
					if len(asked) != n {
						t.Errorf("sweep %d: %d of %d were asked in %d readings", sweep, len(asked), n, readings)
					}
				}
			})
		}
	}
}

// TestFailedBesideOpenOnes: 16 torrents whose question is never answered do
// not keep a 17th from its turn, whether it is known to have failed or not.
func TestFailedBesideOpenOnes(t *testing.T) {
	for _, known := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("known=%v, restarts=%v", known, restart), func(t *testing.T) {
				w, _ := newListWorld(t)
				keeps, items := w.oldFailures(maxMissingChecks + 1)
				last := fmt.Sprint("item", len(keeps))
				if known {
					w.confirmed("item_id='" + last + "'")
				}
				for i := 1; i <= maxMissingChecks; i++ {
					delete(items, fmt.Sprint("item", i)) // missing, not failed
				}
				for range 3 {
					l := whole(items)
					l.CopyFacts = func(_, hash string, _ []BoundFile) []CopyFact {
						if hash == hashOf(len(keeps)) {
							return []CopyFact{CopyHas}
						}
						return []CopyFact{CopyUnknown}
					}
					w.next(l)
					if restart {
						w.restart()
					}
				}
				for i, k := range keeps {
					if got := w.state(k); got != "ready" {
						t.Errorf("title %d is %s", i+1, got)
					}
				}
			})
		}
	}
}

// TestFailedGivenUpAfterTwoTurns: what stays open is given up only once it
// was asked twice, a day apart. The time before the first turn and a reading
// that does not count are no part of that day.
func TestFailedGivenUpAfterTwoTurns(t *testing.T) {
	const ready, failed = "ready", "needs-you/failed-on-account"
	t.Run("one error at a late first turn", func(t *testing.T) {
		w, _ := newListWorld(t)
		keeps, items := w.oldFailures(5 * maxMissingChecks)
		asked := map[string]int{}
		for reading := 1; reading <= 8; reading++ {
			l := whole(items)
			l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
				if asked[id]++; asked[id] == 1 && id > "new64" {
					return nil
				}
				return []CopyFact{CopyHas}
			}
			w.next(l)
			for i, k := range keeps {
				if got := w.state(k); got != ready {
					t.Fatalf("reading %d: title %d is %s", reading, i+1, got)
				}
			}
		}
	})
	for _, tc := range []struct {
		name     string
		readings []string // what the other item answers; "cut": the reading does not count
		want     string
		at       int // the reading that gives up, 0 for none
	}{
		{"never says", []string{"?", "?", "?", "?", "?"}, failed, 5},
		{"never read", []string{"-", "-", "-", "-", "-"}, failed, 5},
		{"says it lacks the file", []string{"?", "no"}, failed, 2},
		{"has it at last", []string{"?", "?", "?", "?", "yes"}, ready, 0},
		{"first ones not counted", []string{"cut", "cut", "cut", "cut", "?", "?", "?", "?", "?"}, failed, 9},
		{"one in between not counted", []string{"?", "?", "?", "?", "cut", "?"}, failed, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			keeps, items := w.oldFailures(1)
			for i, answer := range tc.readings {
				l, refused := whole(items), false
				l.StillAnswered = func() bool { return !refused }
				l.CopyFacts = func(string, string, []BoundFile) []CopyFact {
					refused = answer == "cut"
					switch answer {
					case "-":
						return nil
					case "yes":
						return []CopyFact{CopyHas}
					case "no":
						return []CopyFact{CopyLacks}
					}
					return []CopyFact{CopyUnknown}
				}
				w.next(l)
				want := ready
				if tc.at > 0 && i+1 >= tc.at {
					want = failed
				}
				if got := w.state(keeps[0]); got != want {
					t.Errorf("reading %d: %s, want %s", i+1, got, want)
				}
			}
		})
	}
}

// TestFailedBesideOddAnswer: an item the list leaves out, and whose own
// lookup answers nothing that can be used, leaves its own torrent open for a
// day and no other.
func TestFailedBesideOddAnswer(t *testing.T) {
	w, _ := newListWorld(t)
	_, items := w.oldFailures(2)
	delete(items, "new01")
	delete(items, "new02")
	h := must(w.s.AllRoutes(t.Context(), 1))[0]
	h.ItemID = "second"
	check(t, w.s.PutRoute(t.Context(), h))
	for reading := 1; reading <= 5; reading++ {
		l := whole(items)
		l.CanMiss = false
		l.CheckMissing = func(id, _ string) RouteStatus {
			if id != "second" {
				t.Errorf("asked for %s", id)
			}
			return ""
		}
		w.next(l)
		for item, at := range map[string]int{"item1": 5, "item2": 2, "second": 99} {
			var status RouteStatus
			check(t, w.db.QueryRowContext(t.Context(), `SELECT status FROM keep_routes WHERE item_id=?`, item).Scan(&status))
			want := RoutePresent
			if reading >= at {
				want = RouteFailed
			}
			if status != want {
				t.Errorf("reading %d: %s is %s, want %s", reading, item, status, want)
			}
		}
	}
}

package keep

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
)

// firstFailed reports a stored first failure for an item of account a.
func (w *readyWorld) firstFailed(item string) bool {
	w.t.Helper()
	var at sql.NullInt64
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT first_failed_at FROM keep_routes WHERE item_id=?`, item).Scan(&at))
	return at.Valid
}

func (w *readyWorld) next(l Listing) {
	w.t.Helper()
	w.clock.db = w.clock.db.Add(accountInterval)
	check(w.t, w.s.CompleteRead(w.t.Context(), must(w.s.StartRead(w.t.Context(), "p", "a")), l))
}

// restart opens the store again: what it held in memory is gone.
func (w *readyWorld) restart() {
	accounts := w.s.changes.accounts
	w.s = w.clock.store(w.db)
	w.s.IndexList(accounts)
}

// oldFailures keeps n films whose copies have long failed, each beside a
// finished second item.
func (w *readyWorld) oldFailures(n int) ([]Keep, map[string]ListedCopy) {
	var keeps []Keep
	items := map[string]ListedCopy{}
	for i := 1; i <= n; i++ {
		k, h := w.readyFilm(i, "p", "a")
		keeps = append(keeps, k)
		items[fmt.Sprint("item", i)] = ListedCopy{Hash: h.ContentKey, Status: RouteFailed}
		items[fmt.Sprintf("new%02d", i)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	}
	return keeps, items
}

// healthy keeps films whose copies stay finished, for an account in which the
// others are no outage.
func (w *readyWorld) healthy(from, to int, items map[string]ListedCopy) {
	for i := from; i <= to; i++ {
		_, h := w.readyFilm(i, "p", "a")
		items[fmt.Sprint("item", i)] = ListedCopy{Hash: h.ContentKey, Status: RoutePresent}
	}
}

// TestFailedWaitsForTurn: however many torrents wait for their other items to
// be read, and however often the server starts again, none is judged before
// its turn and all have one. Every fifth has no item with the file. They are
// no outage: a torrent counts once its items were compared.
func TestFailedWaitsForTurn(t *testing.T) {
	for _, tc := range []struct {
		n       int
		restart bool // after every reading
	}{{41, false}, {41, true}, {100, false}, {100, true}} {
		t.Run(fmt.Sprintf("%d, restarts=%v", tc.n, tc.restart), func(t *testing.T) {
			w, _ := newListWorld(t)
			keeps, items := w.oldFailures(tc.n)
			lacks := map[string]bool{}
			for i := 5; i <= tc.n; i += 5 {
				lacks[hashOf(i)] = true
			}
			lost := func() (n int) {
				for i, k := range keeps {
					state := w.state(k)
					if state != "ready" && !lacks[hashOf(i+1)] {
						t.Errorf("title %d has a good copy and is %s", i+1, state)
					}
					if state == "needs-you/failed-on-account" {
						n++
					}
				}
				return n
			}
			for reading := 1; reading <= tc.n/maxMissingChecks+4; reading++ {
				l := whole(items)
				asked := 0
				l.CopyFacts = func(_, hash string, bound []BoundFile) []CopyFact {
					asked++
					if lacks[hash] {
						return []CopyFact{CopyLacks}
					}
					return factsOf([]listedFile{{Path: "movie", Size: 1024, Selected: true}}, bound)
				}
				w.next(l)
				if asked > maxMissingChecks {
					t.Errorf("reading %d asked for %d copies", reading, asked)
				}
				lost()
				if tc.restart {
					w.restart()
				}
			}
			if n := lost(); n != len(lacks) {
				t.Errorf("%d titles are lost, want %d", n, len(lacks))
			}
			for i, k := range keeps {
				told := []string{"kept owner"}
				if lacks[hashOf(i+1)] {
					told = append(told, "lost failed")
				}
				wantSaid(t, w.s, k.TitleKey, told...)
			}
		})
	}
}

// TestFailedManyOtherItems: a torrent with more other items than a reading
// asks for has the same ones asked each time, the first in the list.
func TestFailedManyOtherItems(t *testing.T) {
	w, _ := newListWorld(t)
	k, h := w.readyFilm(1, "p", "a")
	l := whole(map[string]ListedCopy{"item1": {h.ContentKey, RouteFailed}})
	l.Place = map[string]int{"item1": 0}
	var first []string
	for i := range maxMissingChecks + 4 {
		id := fmt.Sprintf("new%02d", (i*7)%(maxMissingChecks+4))
		l.Items[id], l.Place[id] = ListedCopy{h.ContentKey, RoutePresent}, i+1
		first = append(first, id)
	}
	var asked []string
	l.CopyFacts = func(id, _ string, _ []BoundFile) []CopyFact {
		asked = append(asked, id)
		return []CopyFact{CopyLacks}
	}
	for reading := 1; reading <= 5; reading++ {
		asked = nil
		w.next(l)
		if want := first[:maxMissingChecks]; !slices.Equal(asked, want) {
			t.Errorf("reading %d asked %v, want %v", reading, asked, want)
		}
		want := "ready" // the other four may have the file
		if reading == 5 {
			want = "needs-you/failed-on-account" // a day after the first
		}
		if got := w.state(k); got != want {
			t.Errorf("reading %d: %s, want %s", reading, got, want)
		}
	}
}

// TestOutageLeavesOutFailed: a copy known to have failed that is then deleted
// a day or more later is no sign of an outage, neither while it is missed nor
// once it is gone.
func TestOutageLeavesOutFailed(t *testing.T) {
	const total, bad = 40, 9
	for _, tc := range []struct {
		name    string
		cleaned bool // the nine that failed are deleted
		vanish  int  // and so many of the others
		freezes bool
	}{
		{"failed ones deleted", true, 0, false},
		{"failed ones deleted, few others", true, 7, false},
		{"failed ones deleted, over a quarter of the others", true, 8, true},
		{"ten good ones", false, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			l := whole(nil)
			var holds []Hold
			for i := 1; i <= total; i++ {
				_, h := w.readyFilm(i, "p", "a")
				holds = append(holds, h)
				l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
				if i <= bad && tc.cleaned {
					l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RouteFailed}
				}
			}
			w.next(l)
			w.next(l)
			w.clock.db = w.clock.db.Add(lossWindow)
			for i := 1; i <= total; i++ {
				if i <= bad && tc.cleaned || i > bad && i <= bad+tc.vanish {
					delete(l.Items, fmt.Sprint("item", i))
				}
			}
			for reading := range 4 {
				w.next(l)
				if got := frozenAccount(t, w.s); got != tc.freezes {
					t.Errorf("reading %d: frozen=%v", reading+1, got)
				}
			}
			if r := must(w.s.AllRoutes(t.Context(), holds[0].ID))[0]; !tc.freezes && r.Status != RouteGone {
				t.Errorf("a deleted copy is %s", r.Status)
			}
		})
	}
}

// TestFirstFailedMark: which copies keep the time of their first failure. On
// one that is gone it says that the copy had failed before.
func TestFirstFailedMark(t *testing.T) {
	const good, failed, none = RoutePresent, RouteFailed, RouteGone
	for _, tc := range []struct {
		name   string
		lists  []RouteStatus
		frozen int // the reading that ends an account freeze
		want   RouteStatus
		mark   bool
	}{
		{"failed once, then gone", []RouteStatus{failed, none, none}, 0, RouteGone, false},
		{"failed, then gone", []RouteStatus{failed, failed, none, none}, 0, RouteGone, true},
		{"good while judged", []RouteStatus{failed, good}, 0, RoutePresent, false},
		{"good after it failed", []RouteStatus{failed, failed, good}, 0, RoutePresent, false},
		{"good after it was gone", []RouteStatus{failed, failed, none, none, good}, 0, RoutePresent, false},
		{"a thaw while judged", []RouteStatus{failed, failed}, 2, RoutePresent, false},
		{"a thaw, and judged anew", []RouteStatus{failed, failed, failed}, 2, RoutePresent, true},
		{"a thaw after it was gone", []RouteStatus{failed, failed, none, none, none}, 5, RouteGone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := newListWorld(t)
			l := whole(nil)
			var h Hold
			for i := 12; i > 0; i-- { // the others are well: no outage
				_, h = w.readyFilm(i, "p", "a")
				l.Items[fmt.Sprint("item", i)] = ListedCopy{h.ContentKey, RoutePresent}
			}
			for i, status := range tc.lists {
				if l.Items["item1"] = (ListedCopy{h.ContentKey, status}); status == none {
					delete(l.Items, "item1")
				}
				if tc.frozen == i+1 {
					must(w.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
				}
				w.next(l)
			}
			if frozenAccount(t, w.s) {
				t.Error("the account is still frozen")
			}
			if r := must(w.s.AllRoutes(t.Context(), h.ID))[0]; r.Status != tc.want {
				t.Errorf("%s, want %s", r.Status, tc.want)
			}
			if got := w.firstFailed("item1"); got != tc.mark {
				t.Errorf("first failure stored: %v, want %v", got, tc.mark)
			}
		})
	}
}

// TestFailedCopyThenOther: a copy known to have failed stays a reason to look
// at new items of its torrent, whatever state it is listed in since.
func TestFailedCopyThenOther(t *testing.T) {
	for _, tc := range []struct{ name, lists string }{
		{"still failed", "old! new"}, {"no longer listed", "new"}, {"downloading", "old? new"}, {"unknown", "old* new"},
	} {
		for _, by := range []string{"list", "id", "never"} {
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				w, _ := newListWorld(t)
				e1 := episodeFile(1)
				_, keeps := w.pack(e1)
				files := map[string][]listedFile{"new": {e1}}
				w.readBeside(by, "old!", files)
				w.readBeside(by, "old!", files)
				if got := w.state(keeps[0]); got != "needs-you/failed-on-account" {
					t.Fatal(got)
				}
				asked := w.readBeside(by, tc.lists, files)
				if got := w.state(keeps[0]); got != "ready" || asked != "new" {
					t.Errorf("%s, asked %q", got, asked)
				}
			})
		}
	}
}

// TestFailedBesideUnread: another item that cannot be read leaves the title
// Ready for a day after the first reading that asked, and no longer.
func TestFailedBesideUnread(t *testing.T) {
	w, _ := newListWorld(t)
	_, keeps := w.pack(episodeFile(1))
	for reading := 1; reading <= 6; reading++ {
		w.readBeside("list", "old! unread", nil)
		want := "ready"
		if reading >= 5 {
			want = "needs-you/failed-on-account"
		}
		if got := w.state(keeps[0]); got != want {
			t.Errorf("reading %d: %s, want %s", reading, got, want)
		}
	}
	wantSaid(t, w.s, keeps[0].TitleKey, "kept owner", "lost failed")
}

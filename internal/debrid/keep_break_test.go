package debrid

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type noCount struct{ http.ResponseWriter }

func (w noCount) Write(b []byte) (int, error) {
	w.Header().Del("X-Total-Count")
	return w.ResponseWriter.Write(b)
}

// breaking is an account that takes adds, whose list and user answers other may
// give in its place.
func breaking(t *testing.T, kind string, rows []findRow, other func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool) (*listedAccount, *Service) {
	a := &listedAccount{lifecycleAccount: newLifecycle(t, kind, "ready"), rows: rows}
	intercept(t, a.lifecycleAccount, func(w http.ResponseWriter, r *http.Request) bool {
		return other != nil && other(a, w, r) || a.serve(w, r)
	})
	return a, keepAll(a.service(store.OpenTest(t), nil))
}

func addFilm(t *testing.T, s *Service) (KeepReceipt, error) {
	return s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}))
}

// However often the reading of a list breaks off, and whatever ends it, what
// its newest page showed is known, and no add leaves for a torrent on it.
func TestKeepBrokenReadingKeepsTheNewestPage(t *testing.T) {
	const rd, tb = config.DebridRealDebrid, config.DebridTorBox
	changes := func(a *listedAccount) {
		id := 90000 + a.asked
		a.rows = append([]findRow{{strconv.Itoa(id), fmt.Sprintf("%040x", id), "finished"}}, a.rows...)
	}
	later := func(do func(*listedAccount, http.ResponseWriter) bool) func(*listedAccount, int, http.ResponseWriter) bool {
		return func(a *listedAccount, page int, w http.ResponseWriter) bool { return page%2 == 0 && do(a, w) }
	}
	status := func(code int) func(*listedAccount, int, http.ResponseWriter) bool {
		return later(func(_ *listedAccount, w http.ResponseWriter) bool { w.WriteHeader(code); return code >= 400 })
	}
	body := func(kind, list string) func(*listedAccount, int, http.ResponseWriter) bool {
		return later(func(a *listedAccount, w http.ResponseWriter) bool {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(a.rows)))
			fmt.Fprint(w, wholeList(kind, list))
			return true
		})
	}
	for _, tc := range []struct {
		name, kind string
		rows       int
		noCount    bool
		page       func(*listedAccount, int, http.ResponseWriter) bool
	}{
		{"the list changes", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { changes(a); return false })},
		{"it changes before the last check", rd, 6000, false, func(a *listedAccount, page int, _ http.ResponseWriter) bool {
			if page == 3 {
				changes(a)
			}
			return false
		}},
		{"an old item is removed", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { a.rows = a.rows[:len(a.rows)-1]; return false })},
		{"no count", rd, 300, true, nil},
		{"no count, a full page", rd, 6000, true, nil},
		{"an error", rd, 6000, false, status(502)},
		{"a page in part", rd, 6000, false, status(206)},
		{"an empty page", rd, 6000, false, body(rd, "[]")},
		{"no list", rd, 6000, false, body(rd, "null")},
		{"a row twice", rd, 6000, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { a.rows[5500].id = "1001"; return false })},
		{"the list changes", tb, 1238, false, later(func(a *listedAccount, _ http.ResponseWriter) bool { changes(a); return false })},
		{"an error", tb, 1238, false, status(502)},
		{"a page in part", tb, 1238, false, status(206)},
		{"an empty page", tb, 1238, false, body(tb, "[]")},
		{"no list", tb, 1238, false, body(tb, "null")},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			rows := many(tc.rows)
			rows[0].hash, rows[tc.rows-1].hash = testHash, keepHash(5)
			a, s := breaking(t, tc.kind, rows, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				return tc.noCount && r.URL.Path == "/torrents" && a.serve(noCount{w}, r)
			})
			newest := rows[:100] // as the last newest page showed them
			a.broken = func(page int, w http.ResponseWriter) bool {
				if page == 1 || tc.kind == tb && page%2 == 1 { // TorBox's list is read up to three times
					newest = slices.Clone(a.rows[:100])
				}
				return tc.page != nil && tc.page(a, page, w)
			}
			for reading := 1; reading <= 3; reading++ {
				inv := readInventories(s, t.Context())[0]
				if a.readings() != 1 || inv.Err != nil || inv.Left {
					t.Errorf("reading %d: left out %t: %v", reading, inv.Left, inv.Err)
				}
				known := 0
				for _, r := range newest {
					known += len(inv.Items[r.hash])
				}
				if known != 100 {
					t.Errorf("reading %d: %d of the newest 100 are known", reading, known)
				}
				if reading < 3 {
					a.clock.add(10 * time.Minute)
				}
			}
			if r, err := addFilm(t, s); r.Sent || r.Outcome != KeepReused || a.adds.Load() != 0 {
				t.Errorf("sent %t, %v: %v", r.Sent, r.Outcome, err)
			}
		})
	}
}

// A page that contradicts itself shows nothing, to an add as to a reading.
func TestKeepPageThatContradictsItself(t *testing.T) {
	row := wholeRow(config.DebridRealDebrid)
	for name, tc := range map[string]struct {
		count, list string
		sent        bool
	}{
		"guard: nothing there":     {"0", "[]", true},
		"rows counted, none there": {"40", "[]", false},
		"more rows than counted":   {"1", "[" + row + "," + strings.Replace(row, `"1"`, `"2"`, 1) + "]", false},
		"a count of another kind":  {"x", "[]", false},
	} {
		for _, read := range []bool{false, true} { // the account was to be read before
			t.Run(fmt.Sprintf("%s/read before %t", name, read), func(t *testing.T) {
				a, s := breaking(t, config.DebridRealDebrid, nil, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					if r.URL.Path != "/torrents" {
						return false
					}
					w.Header().Set("X-Total-Count", tc.count)
					fmt.Fprint(w, tc.list)
					return true
				})
				for i := 0; read && i < 3; i++ {
					if inv := readInventories(s, t.Context())[0]; (inv.Err == nil) != tc.sent {
						t.Errorf("reading %d: %v", i, inv.Err)
					}
					a.clock.add(keepPauseMax)
				}
				if tc.count == "1" {
					a.hash.Store(testHash)
				}
				if r, err := addFilm(t, s); r.Sent != tc.sent {
					t.Errorf("sent %t, %v: %v", r.Sent, r.Outcome, err)
				}
			})
		}
	}
}

// A newest page that failed is the answer of all who need it until the next
// try, which comes later each time.
func TestKeepFailedPageIsShared(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
		t.Run(kind, func(t *testing.T) {
			a, s := breaking(t, kind, []findRow{{"6", keepHash(6), "finished"}}, nil)
			readInventories(s, t.Context())
			a.clock.add(keepPageLife)
			pages := 0
			a.with(func() {
				a.broken = func(_ int, w http.ResponseWriter) bool { pages++; w.WriteHeader(http.StatusBadGateway); return true }
			})
			for try, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
				var all sync.WaitGroup
				for range 5 {
					all.Go(func() {
						if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Due || inv.Left != (try >= 2) {
							t.Errorf("try %d: due %t, left out %t: %v", try, inv.Due, inv.Left, inv.Err)
						}
					})
				}
				all.Wait()
				if r, err := addFilm(t, s); r.Sent || err == nil {
					t.Errorf("sent %t: %v", r.Sent, err)
				}
				a.clock.add(wait - time.Second)
				readInventories(s, t.Context())
				a.with(func() {
					if pages != try+1 {
						t.Errorf("try %d: %d requests", try, pages)
					}
				})
				a.clock.add(time.Second)
			}
		})
	}
}

// What Ether itself holds back is no failure of the account, whatever became of
// its readings before: nobody leaves it out for that, and nothing waits.
func TestKeepBusySlotIsNoFailure(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, many(6000)...)
	a.with(func() { a.broken = refusePage(2) })
	for range 3 {
		readInventories(s, t.Context())
		a.clock.add(10 * time.Minute)
	}
	e, taken := s.active()[0], 0
	for e.sem.tryAcquire(1) {
		taken++
	}
	for range 4 {
		if inv := readInventories(s, t.Context())[0]; !errors.Is(inv.Err, core.ErrWaitingForSlot) || inv.Left {
			t.Errorf("busy: left out %t: %v", inv.Left, inv.Err)
		}
	}
	for range taken {
		e.sem.release()
	}
	if inv := readInventories(s, t.Context())[0]; inv.Err != nil {
		t.Errorf("free again: %v", inv.Err)
	}
}

// What is read of an account that was removed meanwhile is nobody's, though its
// key comes back.
func TestKeepAnswerForARemovedAccount(t *testing.T) {
	for _, kind := range obsListingKinds {
		for name, ask := range map[string]func(*Service, *entry){
			"a reading": func(s *Service, e *entry) { s.keepInventory(readCtx(t, s), e, e.config(), true) },
			"an item":   func(s *Service, e *entry) { s.lookupKeepItem(t.Context(), e, ObservedTorrent, "88") },
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				var once sync.Once
				remove := func() {
					once.Do(func() {
						cfg := s.Config()
						s.UpdateConfig(config.Debrid{})
						s.UpdateConfig(cfg)
					})
				}
				a.hold.Store(&remove)
				ask(s, s.active()[0])
				a.with(func() { a.rows = nil })
				a.readings()
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items) != 0 || a.readings() != 1 {
					t.Errorf("%+v: %v", inv.Items, inv.Err)
				}
			})
		}
	}
}

func readCtx(t *testing.T, s *Service) context.Context {
	return WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return s.now(), nil }, nil)
}

// A key that names another user than before names another account: nothing of
// the first one is left, though the list of the second is not read whole.
func TestKeepAnotherUserBehindTheKey(t *testing.T) {
	var other atomic.Bool
	a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		if !other.Load() || r.URL.Path != "/user" {
			return false
		}
		a.with(func() { a.page = 0 })
		fmt.Fprint(w, `{"username":"another","type":"premium"}`)
		return true
	})
	first := readInventories(s, t.Context())[0]
	other.Store(true)
	a.with(func() {
		for i := range a.rows {
			a.rows[i].id, a.rows[i].hash = strconv.Itoa(50000+i), fmt.Sprintf("%040x", 50000+i)
		}
		a.broken = refusePage(2)
	})
	a.clock.add(keepReadingLife)
	inv := readInventories(s, t.Context())[0]
	if inv.Err != nil || inv.Fingerprint == first.Fingerprint || len(inv.Items) != 100 || len(inv.Items[testHash]) != 0 {
		t.Errorf("%d items: %v", len(inv.Items), inv.Err)
	}
}

// An account whose user cannot be read is no account to serve. It counts like
// its newest page: left out after the third failure, and back with the first
// good answer. A slot nobody gets is no failure.
func TestKeepAccountWithoutItsUser(t *testing.T) {
	for _, kind := range obsListingKinds {
		t.Run(kind, func(t *testing.T) {
			var down atomic.Bool
			asked := 0
			a, s := breaking(t, kind, []findRow{{"88", testHash, "finished"}}, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if obsAccounts[r.URL.Path] == "" || !down.Load() {
					return false
				}
				a.with(func() { asked++ })
				w.WriteHeader(http.StatusBadGateway)
				return true
			})
			down.Store(true)
			e, taken := s.active()[0], 0
			for e.sem.tryAcquire(1) {
				taken++
			}
			for range 4 {
				if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Left {
					t.Errorf("busy: left out %t: %v", inv.Left, inv.Err)
				}
			}
			for range taken {
				e.sem.release()
			}
			for try, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
				for range 3 {
					if inv := readInventories(s, t.Context())[0]; inv.Err == nil || inv.Left != (try == 2) {
						t.Errorf("try %d: left out %t: %v", try, inv.Left, inv.Err)
					}
				}
				if a.with(func() {}); asked != try+1 {
					t.Errorf("try %d: %d requests", try, asked)
				}
				a.clock.add(wait)
			}
			down.Store(false)
			if inv := readInventories(s, t.Context())[0]; inv.Err != nil || inv.Left || len(inv.Items[testHash]) != 1 {
				t.Errorf("a good answer: left out %t: %v", inv.Left, inv.Err)
			}
		})
	}
}

// An item known only from a reading that no longer counts is one to ask for: by
// its id, once, and no add leaves while it is there.
func TestKeepOldReadingIsAHint(t *testing.T) {
	for _, there := range []bool{true, false} {
		t.Run(fmt.Sprintf("still there %t", there), func(t *testing.T) {
			infos := 0
			a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, _ http.ResponseWriter, r *http.Request) bool {
				if strings.HasPrefix(r.URL.Path, "/torrents/info/") {
					a.with(func() { infos++ })
				}
				return false
			})
			readInventories(s, t.Context())
			a.with(func() {
				a.broken = refusePage(2)
				if !there {
					a.rows = a.rows[:len(a.rows)-1]
				}
			})
			a.clock.add(keepReadingLife + time.Minute)
			inv := readInventories(s, t.Context())[0]
			if inv.Err != nil || len(inv.Items[testHash]) != 1 || a.readings() != 2 {
				t.Fatalf("%+v: %v", inv.Items[testHash], inv.Err)
			}
			if !there {
				if state, err := stateNow(t, inv, testHash, inv.Items[testHash][0].ID); state != ObservedFailed || err != nil {
					t.Errorf("%v: %v", state, err)
				}
				return
			}
			if r, err := addFilm(t, s); r.Outcome != KeepReused || a.adds.Load() != 0 || infos != 1 {
				t.Errorf("%v, %d adds, %d reads of the item: %v", r.Outcome, a.adds.Load(), infos, err)
			}
		})
	}
}

// TorBox's queue that is no list says nothing of the entries: those of the last
// reading stay, and the account is used.
func TestKeepQueueThatIsNoList(t *testing.T) {
	var broken atomic.Bool
	a, s := breaking(t, config.DebridTorBox, []findRow{{"88", testHash, "finished"}}, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		if !broken.Load() || r.URL.Path != tbQueuePath {
			return false
		}
		fmt.Fprint(w, `{"success":true,"data":null}`)
		return true
	})
	a.queue = []findRow{{"9", keepHash(9), ""}}
	readInventories(s, t.Context())
	broken.Store(true)
	for i := range 4 {
		a.clock.add(keepReadingLife)
		inv := readInventories(s, t.Context())[0]
		if inv.Err != nil || inv.Left || len(inv.Items[keepHash(9)]) != 1 || len(inv.Items[testHash]) != 1 {
			t.Errorf("reading %d: left out %t, %+v: %v", i, inv.Left, inv.Items, inv.Err)
		}
	}
}

// The spent allowance of a step is reported as itself, also by the look at the
// item after its files could not be read.
func TestKeepSpentRequestsAreNoAnswer(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, findRow{"88", testHash, "finished"})
	inv := readInventories(s, t.Context())[0]
	a.with(func() { a.rows[0].state = "moving" })
	for n, want := range map[int64]error{0: ErrKeepRequestsSpent, 1: ErrKeepRequestsSpent, 2: ErrListIncomplete} {
		if _, err := inv.Files(WithKeepRequests(t.Context(), n), testHash, "88"); !errors.Is(err, want) {
			t.Errorf("%d requests: %v, want %v", n, err, want)
		}
	}
}

// A torrent on the newest page whose id cannot be read is there and nobody can
// ask for it. It is known as long as the page shows it, though the list never
// reads whole.
func TestKeepTorrentWithoutAnID(t *testing.T) {
	for _, whole := range []bool{true, false} {
		t.Run(fmt.Sprintf("the list reads whole %t", whole), func(t *testing.T) {
			var gone atomic.Bool
			a, s := breaking(t, config.DebridRealDebrid, many(6000), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if gone.Load() || r.URL.Path != "/torrents" || r.URL.Query().Get("offset") != "" {
					return false
				}
				a.with(func() { a.page++ })
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				rows := []string{`{"id":7,"hash":"` + testHash + `","status":"downloaded"}`}
				for i := 1; i < limit; i++ {
					rows = append(rows, a.rows[i].listed(a.kind, i))
				}
				w.Header().Set("X-Total-Count", "6000")
				fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
				return true
			})
			a.rows[len(a.rows)-1].hash = keepHash(5)
			if !whole {
				a.broken = refusePage(2)
			}
			for i := range 3 {
				inv := readInventories(s, t.Context())[0]
				if inv.Err != nil || inv.Uncertain[testHash] != (i < 2) || len(inv.Items[testHash]) != 0 {
					t.Errorf("reading %d: uncertain %t, %+v: %v", i, inv.Uncertain[testHash], inv.Items[testHash], inv.Err)
				}
				gone.Store(i == 1)
				a.clock.add(keepPageLife)
			}
		})
	}
}

// A page that does not come within the time of a reading is one that failed. A
// caller that leaves before is not.
func TestKeepSlowPageIsAFailure(t *testing.T) {
	for cause, want := range map[error]int{errKeepReadSlow: 1, context.Canceled: 0} {
		t.Run(cause.Error(), func(t *testing.T) {
			a, s := newListed(t, config.DebridRealDebrid)
			ctx, cancel := context.WithCancelCause(t.Context())
			a.broken = func(int, http.ResponseWriter) bool { cancel(cause); return true }
			e := s.active()[0]
			if err := s.readKeepPage(ctx, e, e.keepKnown()); err == nil || e.keepKnown().page.failed != want {
				t.Errorf("%d failures, want %d: %v", e.keepKnown().page.failed, want, err)
			}
		})
	}
}

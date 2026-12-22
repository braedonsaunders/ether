package debrid

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
// its newest page showed is known, and no add leaves for a torrent on it. The
// account is used if a reading ended before.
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
		for _, before := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/read before %t", tc.kind, tc.name, before), func(t *testing.T) {
				rows := many(tc.rows)
				rows[0].hash, rows[tc.rows-1].hash = testHash, keepHash(5)
				var broken atomic.Bool
				a, s := breaking(t, tc.kind, rows, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					return broken.Load() && tc.noCount && r.URL.Path == "/torrents" && a.serve(noCount{w}, r)
				})
				if before {
					readInventories(s, t.Context())
					a.readings()
					a.clock.add(keepReadingLife + time.Minute)
				}
				broken.Store(true)
				newest := rows[:100] // as the last newest page showed them
				a.broken = func(page int, w http.ResponseWriter) bool {
					if page == 1 || tc.kind == tb && page%2 == 1 { // TorBox's list is read up to three times
						newest = slices.Clone(a.rows[:100])
					}
					return tc.page != nil && tc.page(a, page, w)
				}
				for reading := 1; reading <= 3; reading++ {
					inv := readInventories(s, t.Context())[0]
					if a.readings() != 1 || (inv.Err == nil) != before || inv.Left != (!before && reading == 3) {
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
	readInventories(s, t.Context())
	a.with(func() { a.broken = refusePage(2) })
	a.clock.add(keepReadingLife)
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
// the first one is left, no failure or missing torrent either, though the list
// of the second is not read whole.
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
	k := s.active()[0].keepKnown()
	k.missed(testHash)
	k.whole.failed, k.seek.failed = 5, 5
	a.clock.add(keepReadingLife)
	inv := readInventories(s, t.Context())[0]
	if inv.Err == nil || inv.Left || inv.Fingerprint == first.Fingerprint || len(inv.Items) != 5000 || len(inv.Items[testHash]) != 0 {
		t.Errorf("%d items, left out %t: %v", len(inv.Items), inv.Left, inv.Err)
	}
	if k.whole.failed != 1 || k.seek.failed != 0 || len(k.want) != 0 {
		t.Errorf("%d failures, %d searches, missing %v", k.whole.failed, k.seek.failed, k.want)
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
				var rows []string
				for i := range limit {
					rows = append(rows, a.rows[i].listed(a.kind, i))
				}
				if limit > 1 {
					rows[1] = `{"id":7,"hash":"` + testHash + `","status":"downloaded"}`
				}
				w.Header().Set("X-Total-Count", "6000")
				fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
				return true
			})
			a.rows[len(a.rows)-1].hash = keepHash(5)
			if !whole {
				gone.Store(true)
				readInventories(s, t.Context())
				gone.Store(false)
				a.clock.add(keepReadingLife)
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

// failing makes the account's list answer as an answer to one request of it, as
// long as it says so.
func failing(t *testing.T, kind string, rows []findRow, answer func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool) (*listedAccount, *Service, *atomic.Bool) {
	on := &atomic.Bool{}
	a, s := breaking(t, kind, rows, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
		list := map[string]string{config.DebridRealDebrid: "/torrents", config.DebridOffcloud: "/cloud/history", config.DebridAllDebrid: "/v4.1/magnet/status"}[kind]
		return on.Load() && (r.URL.Path == list || kind == config.DebridTorBox && (r.URL.Path == tbListPath || r.URL.Path == tbQueuePath)) &&
			r.URL.Query().Get("id") == "" && answer(a, w, r)
	})
	return a, s, on
}

// relist is the account's own answer to r with its body changed.
func relist(a *listedAccount, w http.ResponseWriter, r *http.Request, change func(string) string) bool {
	rec := httptest.NewRecorder()
	a.serve(rec, r)
	for name, v := range rec.Header() {
		w.Header()[name] = v
	}
	w.Header().Del("Content-Length")
	_, _ = w.Write([]byte(change(rec.Body.String())))
	return true
}

// bigRows makes the rows too large for half a page.
func bigRows(body string) string {
	return strings.ReplaceAll(body, `"status"`, `"filename":"`+strings.Repeat("x", 1800)+`","status"`)
}

// Until the list of an account was read whole once, a part of it is no reason
// to add anything: whatever ended the reading, no add leaves for a torrent the
// account has, and its rows are known. A reading that ended before, however
// old, says enough.
func TestKeepNoAddBeforeAWholeReading(t *testing.T) {
	page := func(r *http.Request) (offset string, limit int) {
		limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
		return r.URL.Query().Get("offset"), limit
	}
	refuse := func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
	for _, tc := range []struct {
		name        string
		rows, known int // of them, once the reading broke off
		answer      func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool
	}{
		{"the whole list fails", 1241, 0, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			_, limit := page(r)
			return limit == rdListPage && refuse(w)
		}},
		{"its second page fails", 6000, 5000, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			offset, _ := page(r)
			return offset != "" && refuse(w)
		}},
		{"no count", 300, 300, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool { return a.serve(noCount{w}, r) }},
		{"a count one too high", 1241, 0, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			_, limit := page(r)
			return limit == rdListPage && relist(a, w, r, func(body string) string {
				w.Header().Set("X-Total-Count", "1242")
				return body
			})
		}},
		{"the list grows between two pages", 6000, 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			offset, _ := page(r)
			return offset != "" && relist(a, w, r, func(body string) string {
				w.Header().Set("X-Total-Count", "6001")
				return body
			})
		}},
		{"half pages too large", 5000, 0, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool { return relist(a, w, r, bigRows) }},
	} {
		for _, always := range []bool{false, true} {
			for _, before := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/always %t/read before %t", tc.name, always, before), func(t *testing.T) {
					a, s, on := failing(t, config.DebridRealDebrid, many(tc.rows), tc.answer)
					if before {
						readInventories(s, t.Context())
						a.clock.add(keepReadingLife + time.Hour)
					}
					on.Store(true)
					var waited, left int
					for i := range 60 {
						inv := readInventories(s, t.Context())[0]
						if !always {
							on.Store(false)
						}
						if i == 0 && !before && len(inv.Items) != tc.known {
							t.Errorf("%d items are known, want %d", len(inv.Items), tc.known)
						}
						if inv.Err != nil {
							waited++
						}
						if inv.Left {
							left++
						}
						a.hash.Store(a.rows[200+i].hash)
						film := keepFilm()
						film.InfoHash = a.rows[200+i].hash
						if inv.Err == nil && len(inv.Items[film.InfoHash]) == 0 {
							t.Errorf("title %d: not there, and no error", i)
						}
						if i%20 == 0 || inv.Err == nil && len(inv.Items[film.InfoHash]) == 0 {
							_, _ = s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true}))
						}
						a.clock.add(10 * time.Second)
					}
					if n := a.adds.Load(); n != 0 {
						t.Errorf("%d torrents of the account were added again", n)
					}
					if (waited == 60) != (always && !before) || (waited == 0) != before || (left > 0) != (always && !before) {
						t.Errorf("%d of 60 titles waited, %d for no longer", waited, left)
					}
				})
			}
		}
	}
}

// A row of the list means the same to a reading and to an add. Real-Debrid's
// rows with blanks around the hash are items like any other. When no row has an
// id it can be asked for by, the page is no answer, and what was known stays.
func TestKeepRowIsReadOneWay(t *testing.T) {
	blank := func(body string) string { return strings.ReplaceAll(body, `"hash":"`, `"hash":" `) }
	number := func(body string) string {
		return strings.ReplaceAll(strings.ReplaceAll(body, `"id":"`, `"id":`), `","hash"`, `,"hash"`)
	}
	for _, before := range []bool{false, true} {
		for name, tc := range map[string]struct {
			change func(string) string
			serves bool
		}{"blanks": {blank, true}, "ids of another type": {number, false}} {
			t.Run(fmt.Sprintf("%s/read before %t", name, before), func(t *testing.T) {
				a, s, on := failing(t, config.DebridRealDebrid, many(300), func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
					return relist(a, w, r, tc.change)
				})
				if before {
					readInventories(s, t.Context())
					a.clock.add(keepReadingLife)
				}
				on.Store(true)
				inv := readInventories(s, t.Context())[0]
				if (inv.Err == nil) != tc.serves || (len(inv.Items) == 300) != (tc.serves || before) {
					t.Errorf("%d items: %v", len(inv.Items), inv.Err)
				}
				if r, err := addFilm(t, s); r.Sent {
					t.Errorf("%v: %v", r.Outcome, err)
				}
			})
		}
	}
}

// Nothing is kept of a page that is refused, whatever it is refused for: not
// as the newest page, not as an item, and not as something to ask for.
func TestKeepRefusedPageLeavesNothing(t *testing.T) {
	for name, answer := range map[string]func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool{
		"the account's key for an id": func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return relist(a, w, r, func(body string) string { return strings.Replace(body, `"1001"`, `"`+testKey+`"`, 1) })
		},
		"more rows than asked for, no count": func(a *listedAccount, w http.ResponseWriter, _ *http.Request) bool {
			var rows []string
			for i := range rdListPage + 1 {
				rows = append(rows, findRow{strconv.Itoa(1000 + i), fmt.Sprintf("%040x", i+1), "finished"}.listed(a.kind, i))
			}
			fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, on := failing(t, config.DebridRealDebrid, many(50), answer)
			on.Store(true)
			inv := readInventories(s, t.Context())[0]
			k := s.active()[0].keepKnown()
			if inv.Err == nil || len(inv.Items) != 0 || len(k.changes) != 0 || len(k.page.rows) != 0 || !k.page.at.IsZero() {
				t.Errorf("%d items, %d changes, %d rows on the page: %v", len(inv.Items), len(k.changes), len(k.page.rows), inv.Err)
			}
		})
	}
}

// A reading ended only if each of its pages was read and joined to the one
// before. Any other leaves the last one in place and is made again after a
// minute.
func TestKeepReadingEndsWithEveryJoin(t *testing.T) {
	unread := func(body string) string { return strings.Replace(body, `"id":"`, `"id":"","was":"`, 1) }
	for _, tc := range []struct {
		name, kind string
		rows       int
		answer     func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool
	}{
		{"the row between two pages", config.DebridRealDebrid, 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return r.URL.Query().Get("offset") != "" && relist(a, w, r, unread)
		}},
		{"the last check of the first row", config.DebridRealDebrid, 6000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return r.URL.Query().Get("limit") == "1" && relist(a, w, r, unread)
		}},
		{"half a page too large", config.DebridRealDebrid, 5000, func(a *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			return relist(a, w, r, bigRows)
		}},
		{"one entry for the queue", config.DebridTorBox, 50, func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != tbQueuePath {
				return false
			}
			fmt.Fprintf(w, `{"success":true,"data":{"id":8,"hash":%q,"name":"Film","type":"torrent"}}`, keepHash(8))
			return true
		}},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			a, s, on := failing(t, tc.kind, many(tc.rows), tc.answer)
			last := testHash // far down the list
			if tc.kind == config.DebridTorBox {
				a.queue, last = []findRow{{"8", keepHash(8), ""}, {"9", keepHash(9), ""}}, keepHash(9)
			}
			readInventories(s, t.Context())
			a.readings()
			a.clock.add(keepReadingLife)
			on.Store(true)
			for i := range 2 {
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || len(inv.Items[last]) != 1 || a.readings() != 1 {
					t.Errorf("reading %d: %d items, %v: %v", i, len(inv.Items), inv.Items[last], inv.Err)
				}
				a.clock.add(keepPauseMin)
			}
		})
	}
}

// Where an add settles by itself what the account holds, a reading that fails
// stops nothing while the last one counts. After it the account is not known.
func TestKeepReadingFailsWhereAnAddSettles(t *testing.T) {
	for _, tc := range []struct{ kind, path string }{
		{config.DebridTorBox, tbQueuePath}, {config.DebridTorBox, tbListPath}, {config.DebridAllDebrid, "/v4.1/magnet/status"},
	} {
		t.Run(tc.kind+tc.path, func(t *testing.T) {
			a, s, on := failing(t, tc.kind, many(50), func(_ *listedAccount, w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == tc.path {
					w.WriteHeader(http.StatusBadGateway)
				}
				return r.URL.Path == tc.path
			})
			readInventories(s, t.Context())
			on.Store(true)
			a.clock.add(time.Hour)
			for range 4 { // the scheduled reading comes round
				s.ObserveKeepAccounts(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil })
				if inv := readInventories(s, t.Context())[0]; inv.Err != nil || inv.Left || len(inv.Items) != 50 {
					t.Errorf("%d items, left out %t: %v", len(inv.Items), inv.Left, inv.Err)
				}
				a.clock.add(keepPauseMax)
			}
			a.clock.add(keepReadingLife)
			if inv := readInventories(s, t.Context())[0]; inv.Err == nil || !inv.Left {
				t.Errorf("too old: left out %t: %v", inv.Left, inv.Err)
			}
		})
	}
}

// The provider that answers "too many requests" was asked, and three times in a
// row leave the account out. A request that Ether's own pause holds back was
// never made.
func TestKeepThrottleIsAFailure(t *testing.T) {
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered %t", answered), func(t *testing.T) {
			asked := 0
			a, s, on := failing(t, config.DebridRealDebrid, many(50), func(_ *listedAccount, w http.ResponseWriter, _ *http.Request) bool {
				asked++
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			})
			readInventories(s, t.Context())
			a.clock.add(time.Hour)
			on.Store(true)
			e := s.active()[0]
			for try := 1; try <= 3; try++ {
				if !answered {
					e.api.pause(time.Minute)
				}
				inv := readInventories(s, t.Context())[0]
				failed := e.keepKnown().page.failed
				if inv.Err == nil || answered && (asked != try || failed != try || inv.Left != (try == 3)) || !answered && (asked != 0 || failed != 0 || inv.Left) {
					t.Errorf("try %d: %d requests, %d failures, left out %t: %v", try, asked, failed, inv.Left, inv.Err)
				}
				a.clock.add(keepPauseMax)
			}
		})
	}
}

// What an answer says is written to the account it was asked of. An entry that
// was replaced meanwhile writes no reading, though another one names the same
// account, and a removal is not written to the account that came after.
func TestKeepAnswerOfAnotherEntry(t *testing.T) {
	for _, kind := range obsListingKinds {
		for what, read := range map[string]func(ctx context.Context, s *Service, e *entry) error{
			"a reading": func(ctx context.Context, s *Service, e *entry) error {
				s.keepInventory(ctx, e, e.config(), true)
				return nil
			},
			"a look at one": func(ctx context.Context, s *Service, e *entry) error {
				if got := s.lookupKeepItem(ctx, e, ObservedTorrent, "88"); got.Answer != KeepPresent && e.config().Kind != config.DebridOffcloud { // which names it by its history
					return fmt.Errorf("%+v", got)
				}
				return nil
			},
		} {
			t.Run(kind+"/"+what, func(t *testing.T) {
				a, s := newListed(t, kind, findRow{"88", testHash, "finished"})
				cfg := s.Config()
				second := cfg.Providers[0]
				second.ID = "second"
				cfg.Providers = append(cfg.Providers, second)
				s.UpdateConfig(cfg)
				e := s.active()[0]
				var once sync.Once
				remove := func() {
					once.Do(func() {
						only := s.Config()
						only.Providers = only.Providers[1:]
						s.UpdateConfig(only)
					})
				}
				a.hold.Store(&remove)
				if err := read(readCtx(t, s), s, e); err != nil {
					t.Error(err)
				}
				if k := s.active()[0].keepKnown(); k != e.keepKnown() || k.last != nil || !k.page.at.IsZero() || len(k.changes) != 0 {
					t.Error("what an entry that is gone read was kept")
				}
			})
		}
		t.Run(kind+"/a removal", func(t *testing.T) {
			f := newLifecycle(t, kind, "ready")
			var s *Service
			var once sync.Once
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				once.Do(func() {
					cfg := s.Config()
					s.UpdateConfig(config.Debrid{})
					s.UpdateConfig(cfg)
				})
				switch kind {
				case config.DebridAllDebrid:
					fmt.Fprint(w, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`)
				case config.DebridRealDebrid, config.DebridTorrin:
					w.WriteHeader(http.StatusNoContent)
				default:
					fmt.Fprint(w, `{"success":true,"value":[]}`)
				}
				return true
			})
			s = f.service(nil, nil)
			old := s.active()[0]
			if err := old.p.Remove(t.Context(), "88"); err != nil {
				t.Fatal(err)
			}
			if n := len(s.active()[0].keepKnown().changes); n != 0 {
				t.Errorf("%d changes of another entry's removal", n)
			}
		})
	}
}

// An older read of the newest page never replaces a newer one, nor does its
// failure count against it.
func TestKeepOlderPageIsNotKept(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("the older one fails %t", fails), func(t *testing.T) {
			a, s := newListed(t, config.DebridRealDebrid, many(50)...)
			readInventories(s, t.Context())
			e := s.active()[0]
			k := e.keepKnown()
			a.clock.add(keepPageLife)
			started, release := make(chan struct{}), make(chan struct{})
			var first atomic.Bool
			hold := func() {
				if first.CompareAndSwap(false, true) {
					close(started)
					<-release
				}
			}
			a.hold.Store(&hold)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = s.readKeepPage(t.Context(), e, k)
			}()
			<-started
			a.clock.add(time.Minute)
			newer := a.clock.now()
			if err := s.readKeepPage(t.Context(), e, k); err != nil {
				t.Fatal(err)
			}
			if fails {
				a.with(func() {
					a.broken = func(_ int, w http.ResponseWriter) bool { w.WriteHeader(http.StatusBadGateway); return true }
				})
			}
			close(release)
			<-done
			if !k.page.at.Equal(newer) || k.page.failed != 0 {
				t.Errorf("the page of %v before, %d failures", newer.Sub(k.page.at), k.page.failed)
			}
		})
	}
}

// A reading that broke off is written down before its rows are used, by the
// next caller if the first could not.
func TestKeepBrokenReadingIsNotedBeforeItsUse(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, many(6000)...)
	down := errors.New("the database is away")
	noted := 0
	ctx := WithKeepReadings(t.Context(), func(context.Context) (time.Time, error) { return a.clock.now(), nil }, func(_ context.Context, o Observation) error {
		if down == nil {
			noted++
		}
		return down
	})
	a.broken = refusePage(2)
	for i := range 3 {
		inv := readInventories(s, ctx)[0]
		if i < 2 && (!errors.Is(inv.Err, down) || len(inv.Items) != 0) || i == 2 && (errors.Is(inv.Err, down) || len(inv.Items) != 5000 || noted != 1) {
			t.Errorf("caller %d: %d items, noted %d times: %v", i, len(inv.Items), noted, inv.Err)
		}
		if i == 1 {
			down = nil
		}
	}
	if a.readings() != 1 {
		t.Error("read again for it")
	}
}

type deadlines struct {
	http.RoundTripper
	left map[string]time.Duration // by path
}

func (d deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	if at, ok := r.Context().Deadline(); ok {
		d.left[r.URL.Path] = time.Until(at)
	}
	return d.RoundTripper.RoundTrip(r)
}

// The newest page has the time of a reading when an add reads it too, however
// long the add itself has.
func TestKeepPageOfAnAddHasItsTime(t *testing.T) {
	a, s := newListed(t, config.DebridRealDebrid, many(50)...)
	keepAll(s)
	readInventories(s, t.Context())
	a.clock.add(keepPageLife)
	p := s.active()[0].p.(*realDebrid)
	client := *p.opts.HTTPClient
	seen := deadlines{cmp.Or[http.RoundTripper](client.Transport, http.DefaultTransport), map[string]time.Duration{}}
	client.Timeout, client.Transport = 0, seen // its own end is that of one request, without the wait before it
	p.opts.HTTPClient = &client
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	a.hash.Store(keepHash(9))
	film := keepFilm()
	film.InfoHash = keepHash(9)
	if r, err := s.AcquireForKeep(ctx, "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true})); !r.Sent {
		t.Fatalf("%v: %v", r.Outcome, err)
	}
	if left, ok := seen.left["/torrents"]; !ok || left > keepReadTimeout {
		t.Errorf("the page has %v (seen %t)", left, ok)
	}
}

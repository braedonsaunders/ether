package debrid

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (a *findAccount) set(rows ...findRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows, a.lists = rows, 0
}

func (a *findAccount) observe(s *Service) Observation {
	return s.ObserveKeepAccount(a.t.Context(), "account", func(context.Context) (time.Time, error) { return a.clock.now(), nil })
}

// Before an add Ether asks only for what it does not know. An item it knows,
// from a reading of the account however old, an answer about that item or an
// add of its own, is read by its id and the account is not listed. A release
// it knows nothing of costs one read of the newest page on Real-Debrid and
// Offcloud; AllDebrid reads the account inside its upload, and TorBox answers
// "duplicate". An item that is gone is added again.
func TestKeepAddAsksWhatIsNotKnown(t *testing.T) {
	const day = 24 * time.Hour
	finished, moving := findRow{"88", testHash, "finished"}, findRow{"88", testHash, "moving"}
	page := map[string]int{config.DebridRealDebrid: 1, config.DebridOffcloud: 1, config.DebridAllDebrid: 1}
	for _, tc := range []struct {
		name    string
		before  []findRow // the account at the reading
		partial bool      // which is answered in part
		lookup  bool      // or no reading: item 88 was looked up
		now     []findRow // the account at the add
		outcome KeepOutcome
		id      string
		listed  bool // the add costs what an unknown release costs
	}{
		{"nothing read yet", nil, false, false, nil, KeepReady, "77", true},
		{"not in the reading", []findRow{{"5", keepHash(5), "finished"}}, false, false, nil, KeepReady, "77", true},
		{"finished", []findRow{finished}, false, false, []findRow{finished}, KeepReused, "88", false},
		{"finished, read in part", []findRow{finished}, true, false, []findRow{finished}, KeepReused, "88", false},
		{"finished, looked up", nil, false, true, []findRow{finished}, KeepReused, "88", false},
		{"moving", []findRow{moving}, false, false, []findRow{moving}, KeepPending, "88", false},
		{"moving, finished since", []findRow{moving}, false, false, []findRow{finished}, KeepReused, "88", false},
		{"gone since", []findRow{finished}, false, false, nil, KeepReady, "77", true},
		{"failed since", []findRow{finished}, false, false, []findRow{{"88", testHash, "failed"}}, KeepReady, "77", true},
	} {
		for _, kind := range keepAdding {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a := newFindAccount(t, kind, tc.before...)
				s := keepAll(a.service(store.OpenTest(t), nil))
				if tc.partial {
					a.status = 206
				}
				if tc.lookup {
					a.set(finished)
					if l := s.LookupKeepItem(t.Context(), "account", s.active()[0].accountFP(), ObservedTorrent, "88"); l.Answer != KeepPresent {
						t.Fatal(l)
					}
				} else if tc.before != nil {
					a.observe(s)
				}
				a.clock.add(day)
				a.set(tc.now...)
				a.status = 0
				r, err := a.keep(s)
				lists := 0
				if tc.listed {
					lists = page[kind]
				}
				adds := 0
				if tc.id == "77" {
					adds = 1
				}
				if r.Outcome != tc.outcome || r.ItemID != tc.id || int(a.adds.Load()) != adds || a.lists != lists {
					t.Errorf("%v, item %q, %d adds, %d lists, want %v %q %d %d: %v", r.Outcome, r.ItemID, a.adds.Load(), a.lists, tc.outcome, tc.id, adds, lists, err)
				}
				if tc.id == "88" || err != nil {
					return
				}
				// The next add of the hash knows the item this one made.
				a.set()
				a.clock.add(day)
				if r, err := a.keep(s); r.Outcome != KeepReused || r.ItemID != "77" || a.lists != 0 {
					t.Errorf("the second add: %v, item %q, %d lists: %v", r.Outcome, r.ItemID, a.lists, err)
				}
			})
		}
	}
}

// A whole reading drops what it does not list, except what Ether learned after
// it began: an item added while the account was being read is still known.
func TestKeepReadingKeepsWhatIsNewer(t *testing.T) {
	var k keepKnown
	began := time.UnixMilli(1_900_000_000_000)
	item := func(id string, hash int) ObservedItem {
		return ObservedItem{ObservedTorrent, id, keepHash(hash), ObservedFinished}
	}
	k.learn(item("1", 1), began.Add(-time.Second))
	k.learn(item("2", 2), began.Add(-time.Second))
	k.learn(item("3", 3), began.Add(time.Second))
	k.note([]ObservedItem{item("2", 2)}, began, true)
	for hash, want := range map[int]string{1: "", 2: "2", 3: "3"} {
		if found, err := k.find(&realDebrid{}, keepHash(hash), ""); found.id != want || err != nil {
			t.Errorf("hash %d: %q, want %q: %v", hash, found.id, want, err)
		}
	}
}

// One read of the newest page serves the adds of five minutes. A page that was
// not read, or has a row that may be any torrent, serves none.
func TestKeepAddsShareThePage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rows  []findRow
		after time.Duration
		lists int
		sent  bool
	}{
		{"within its time", nil, keepPageLife - time.Minute, 1, true},
		{"after its time", nil, keepPageLife, 2, true},
		{"a row without a hash", []findRow{{"5", "", "finished"}}, time.Minute, 2, false},
	} {
		for _, kind := range []string{config.DebridRealDebrid, config.DebridOffcloud} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				a := newFindAccount(t, kind, tc.rows...)
				s := keepAll(a.service(store.OpenTest(t), nil))
				for i := range 2 {
					film := keepFilm()
					film.InfoHash = keepHash(i + 1)
					a.hash.Store(film.InfoHash)
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true}))
					if r.Sent != tc.sent {
						t.Errorf("add %d: %v: %v", i, r.Outcome, err)
					}
					if i == 0 {
						a.clock.add(tc.after)
					}
				}
				if a.lists != tc.lists {
					t.Errorf("%d lists, want %d", a.lists, tc.lists)
				}
			})
		}
	}
}

// What stops an add on the account is asked before the account is read for it.
// An item Ether knows needs no add: only what the provider asked for (a wait,
// a refused login) and a waiting Play stop the look at it.
func TestKeepAddAsksWhatStopsItFirst(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []string
		stop  func(*testing.T, *Service, *entry, *findAccount)
		look  bool // a known item is used all the same
	}{
		{"the provider's wait", keepAdding, func(_ *testing.T, _ *Service, e *entry, a *findAccount) {
			e.api.applyPause(a.clock.now().Add(time.Minute))
		}, false},
		{"a refused login", keepAdding, func(t *testing.T, s *Service, e *entry, _ *findAccount) { s.observe(e, ErrAuth) }, false},
		{"a Play waits", keepAdding, func(_ *testing.T, _ *Service, e *entry, _ *findAccount) { e.api.waiting++ }, false},
		{"adds paused after refusals", keepAdding, func(_ *testing.T, _ *Service, e *entry, a *findAccount) { e.addsUntil = a.clock.now().Add(time.Hour) }, true},
		{"the gate of adds", keepAdding, nil, true},
		{"the pace of adds", []string{config.DebridRealDebrid}, func(t *testing.T, s *Service, _ *entry, a *findAccount) {
			film := keepFilm()
			film.InfoHash = keepHash(9)
			a.hash.Store(film.InfoHash)
			if r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: film, Download: true})); !r.Sent {
				t.Fatal(r, err)
			}
			a.hash.Store(testHash)
			s.active()[0].api.known.page = time.Time{}
			a.adds.Store(0)
		}, true},
		{"the minute's adds", []string{config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud}, func(_ *testing.T, _ *Service, e *entry, a *findAccount) {
			e.api.adds = []time.Time{a.clock.now(), a.clock.now(), a.clock.now(), a.clock.now()}
		}, true},
	} {
		for _, kind := range tc.kinds {
			for _, known := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/known %t", kind, tc.name, known), func(t *testing.T) {
					a := newFindAccount(t, kind)
					s := keepAll(a.service(store.OpenTest(t), nil))
					e := s.active()[0]
					if kind == config.DebridRealDebrid {
						e.api.configureRDAdds(20*time.Second, nil)
					}
					if tc.stop != nil {
						tc.stop(t, s, e, a)
					}
					a.set()
					if known {
						a.set(findRow{"88", testHash, "finished"})
						e.api.known.learn(ObservedItem{ObservedTorrent, "88", testHash, ObservedFinished}, a.clock.now())
					}
					began := a.asked
					req := KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm(), Download: true}
					if tc.stop == nil {
						req.Recheck = func(context.Context) error { return errors.New("the job is over") }
					}
					r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(req))
					asked := a.asked - began
					switch {
					case known && tc.look:
						if r.Outcome != KeepReused || r.ItemID != "88" {
							t.Errorf("%v, item %q: %v", r.Outcome, r.ItemID, err)
						}
					case r.Outcome != KeepUnsent || err == nil || asked != 0:
						t.Errorf("%v, %d requests: %v", r.Outcome, asked, err)
					}
					if a.adds.Load() != 0 || a.lists != 0 {
						t.Errorf("%d adds, %d lists", a.adds.Load(), a.lists)
					}
					if tc.name == "the pace of adds" && !known && core.SourceRetryAt(err).IsZero() {
						t.Errorf("no time to come back at: %v", err)
					}
				})
			}
		}
	}
}

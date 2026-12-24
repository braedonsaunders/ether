package debrid

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// A candidate review's account reading proves a miss only when every active
// account can prove absence by its own provider's authority. Decided by each
// reading's flags (the kind's policy, a complete walk, no partial HTTP
// success), never by provider name; presence is always shown.
func TestKeepHeldAuthority(t *testing.T) {
	// One account of each kind, empty: only kinds whose listing proves
	// absence prove a miss.
	for _, kind := range append(slices.Clone(config.DebridKinds), "plugin:fixture") {
		t.Run(kind, func(t *testing.T) {
			s, _ := obsService(t, []string{kind}, nil)
			held, proven := finishedOn(s, keepReadContext(t.Context()), obsClock)
			policy := keepPolicies[kind]
			if want := policy.lists && policy.absence; proven != want || len(held) != 0 {
				t.Fatalf("proven %v, want %v; held %v", proven, want, held)
			}
		})
	}
	for _, tc := range []struct {
		name    string
		kinds   []string
		listing func(string, *http.Request) (int, string)
		clock   bool
		proven  bool
		held    map[string]bool
		part    bool // read in part: not kept for the next review
	}{
		{name: "two accounts that prove absence", kinds: []string{config.DebridRealDebrid, config.DebridAllDebrid}, clock: true, proven: true, held: map[string]bool{}},
		{name: "one account without a listing", kinds: []string{config.DebridRealDebrid, config.DebridPremiumize}, clock: true, held: map[string]bool{}},
		{name: "one rolling history", kinds: []string{config.DebridRealDebrid, config.DebridOffcloud}, clock: true, held: map[string]bool{}},
		{name: "no account", clock: true, held: map[string]bool{}},
		{name: "no clock, no authority", kinds: []string{config.DebridRealDebrid}, held: map[string]bool{}},
		{name: "a partial HTTP success", kinds: []string{config.DebridAllDebrid}, clock: true, held: map[string]bool{},
			listing: func(_ string, r *http.Request) (int, string) { return http.StatusPartialContent, obsEmpty[r.URL.Path] }},
		{name: "one bare object", kinds: []string{config.DebridAllDebrid}, clock: true, held: map[string]bool{heldHashB: true}, part: true,
			listing: func(string, *http.Request) (int, string) {
				return 200, `{"status":"success","data":{"magnets":{"id":2,"hash":"` + heldHashB + `","statusCode":4}}}`
			}},
		{name: "a failed reading", kinds: []string{config.DebridRealDebrid}, clock: true, held: map[string]bool{},
			listing: func(string, *http.Request) (int, string) { return 0, "" }},
		{name: "presence on a presence-only account", kinds: []string{config.DebridTorBox}, clock: true, held: map[string]bool{testHash: true},
			listing: func(_ string, r *http.Request) (int, string) {
				if r.URL.Path == "/queued/getqueued" {
					return 200, ""
				}
				return 200, `{"success":true,"data":[{"id":1,"hash":"` + testHash + `",` + obsHeld(config.DebridTorBox) + `}]}`
			}},
		{name: "a transfer and a finished copy", kinds: []string{config.DebridRealDebrid}, clock: true, proven: true,
			held: map[string]bool{testHash: false, heldHashB: true},
			listing: func(string, *http.Request) (int, string) {
				return 200, `[{"id":"1","hash":"` + testHash + `","status":"downloading"},{"id":"2","hash":"` + heldHashB + `","status":"downloaded"}]`
			}},
		{name: "an unknown state proves no miss", kinds: []string{config.DebridRealDebrid}, clock: true, held: map[string]bool{heldHashB: true},
			listing: func(string, *http.Request) (int, string) {
				return 200, `[{"id":"1","hash":"` + testHash + `","status":"other"},{"id":"2","hash":"` + heldHashB + `","status":"downloaded"}]`
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, tc.kinds, tc.listing)
			var clock func(context.Context) (time.Time, error)
			if tc.clock {
				clock = obsClock
			}
			for range 2 { // a second reading back to back proves no more
				held, proven := finishedOn(s, keepReadContext(t.Context()), clock)
				if proven != tc.proven || !maps.Equal(held, tc.held) {
					t.Fatalf("proven %v, want %v; held %v, want %v", proven, tc.proven, held, tc.held)
				}
				if tc.part {
					tc.held = map[string]bool{}
				}
			}
		})
	}
}

// Candidate reviews share one reading of each account while it counts for the
// matcher, and go by what Ether did there since. An account that cannot be read
// is not asked again for each of them either.
func TestKeepHeldSharesOneReading(t *testing.T) {
	for _, kind := range config.DebridKinds {
		if !keepPolicies[kind].lists {
			continue
		}
		for _, broken := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/broken %v", kind, broken), func(t *testing.T) {
				s, requests := obsService(t, []string{kind}, func(string, *http.Request) (int, string) {
					if broken {
						return 0, ""
					}
					return 200, "" // an empty account
				})
				now := time.Now()
				s.now = func() time.Time { return now }
				review := func() (map[string]bool, bool) { return finishedOn(s, keepReadContext(t.Context()), obsClock) }
				held, proven := review()
				once := requests[kind].Load()
				if want := !broken && keepPolicies[kind].absence; proven != want || len(held) != 0 || once == 0 {
					t.Fatalf("proven %v, want %v; held %v, %d requests", proven, want, held, once)
				}
				for range 4 { // more titles
					if h, p := review(); p != proven || len(h) != 0 {
						t.Fatalf("proven %v, held %v", p, h)
					}
				}
				if n := requests[kind].Load(); n != once {
					t.Fatalf("%d requests for five titles, %d for one", n, once)
				}
				s.active()[0].keepKnown().learn(ObservedItem{ObservedTorrent, "1", testHash, ObservedFinished}, now)
				if h, _ := review(); h[testHash] == broken || requests[kind].Load() != once {
					t.Fatalf("held %v after an add, %d requests", h, requests[kind].Load())
				}
				now = now.Add(keepReadingLife)
				if review(); requests[kind].Load() != 2*once {
					t.Fatalf("%d requests after the reading's time, want %d", requests[kind].Load(), 2*once)
				}
			})
		}
	}
}

// A reading whose time is over shows what may still be there. It says of nothing
// that it is on no account, however often the next reading fails.
func TestKeepHeldExpiredReading(t *testing.T) {
	for _, status := range []int{0, http.StatusUnauthorized, http.StatusTooManyRequests} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			broken := false
			s, _ := obsService(t, []string{config.DebridRealDebrid}, func(string, *http.Request) (int, string) {
				if broken {
					return status, `{"error":"bad_token","error_code":8}`
				}
				return 200, `[{"id":"2","hash":"` + heldHashB + `","status":"downloaded"}]`
			})
			now := time.Now()
			s.now = func() time.Time { return now }
			review := func(want bool) {
				t.Helper()
				held, proven := finishedOn(s, keepReadContext(t.Context()), obsClock)
				if proven != want || !held[heldHashB] {
					t.Fatalf("proven %v, want %v; held %v", proven, want, held)
				}
			}
			review(true)
			broken = true
			now = now.Add(keepReadingLife - time.Second)
			review(true)
			now = now.Add(time.Second)
			review(false) // read again, in vain
			review(false) // not asked for again yet
			now = now.Add(keepReadingLife)
			review(false)
			if broken = false; status != http.StatusTooManyRequests { // whose own time is not on this clock
				now = now.Add(time.Hour)
				review(true)
			}
		})
	}
}

// An enabled account that did not start is not read, so the reading of the
// others proves no miss; a switched-off one is none of Keep's.
func TestKeepHeldAccountNotStarted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		second config.DebridProvider
		proven bool
	}{
		{"off", config.DebridProvider{ID: "two", Kind: config.DebridAllDebrid, APIKey: "key-2"}, true},
		{"did not start", config.DebridProvider{ID: "two", Kind: config.DebridAllDebrid, APIKey: "key-2", Enabled: true}, false},
		{"settings refused", config.DebridProvider{ID: "two", Kind: "no-such-kind", APIKey: "key-2", Enabled: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := obsService(t, []string{config.DebridRealDebrid}, nil)
			real := s.entries[0]
			opts := Options{NewProvider: func(cfg config.DebridProvider, _ ProviderOptions) (Provider, error) {
				if cfg.Kind != config.DebridRealDebrid {
					return nil, errors.New("not started")
				}
				return real.p, nil
			}}
			first := real.config()
			first.Enabled = true
			svc := NewService(config.Debrid{Providers: []config.DebridProvider{first, tc.second}}, opts)
			t.Cleanup(svc.Close)
			held, proven := finishedOn(svc, keepReadContext(t.Context()), obsClock)
			if proven != tc.proven || len(held) != 0 {
				t.Fatalf("proven %v, want %v; held %v", proven, tc.proven, held)
			}
		})
	}
}

var heldHashB = strings.Repeat("cd", 20)

// The accounts that have a torrent, each once and finished if any of its items
// is.
func TestKeepHeldOn(t *testing.T) {
	row := func(hash string, state ObservedState) ObservedItem { return ObservedItem{Hash: hash, State: state} }
	seen := func(id string, rows ...ObservedItem) Observation {
		return Observation{ProviderID: id, Kind: "kind", AccountFP: id, CredentialFP: id, At: time.Unix(1, 0), Current: func() bool { return true },
			Coverage: CoverageComplete, Absence: true, Rows: rows}
	}
	failed := seen("three", row("b", ObservedFinished))
	failed.Coverage = CoverageFailed
	on, _ := keepHeld([]Observation{
		seen("one", row("a", ObservedTransfer), row("b", ObservedAwaitSelection), row("a", ObservedFinished)),
		seen("two", row("a", ObservedTransfer), row("c", ObservedUnknown)),
		failed,
	})
	want := map[string][]KeepPlace{"a": {{"one", true}, {"two", false}}, "b": {{"one", false}}}
	if !reflect.DeepEqual(on, want) {
		t.Errorf("%+v, want %+v", on, want)
	}
}

// finishedOn is KeepHeldOn by hash alone: whether an account has it finished.
func finishedOn(s *Service, ctx context.Context, clock func(context.Context) (time.Time, error)) (map[string]bool, bool) {
	on, proven := s.KeepHeldOn(ctx, clock)
	held := make(map[string]bool, len(on))
	for hash, places := range on {
		held[hash] = slices.ContainsFunc(places, func(p KeepPlace) bool { return p.Finished })
	}
	return held, proven
}

package debrid

import (
	"context"
	"errors"
	"maps"
	"net/http"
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
			held, proven := s.KeepHeld(keepReadContext(t.Context()), obsClock)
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
	}{
		{name: "two accounts that prove absence", kinds: []string{config.DebridRealDebrid, config.DebridAllDebrid}, clock: true, proven: true, held: map[string]bool{}},
		{name: "one account without a listing", kinds: []string{config.DebridRealDebrid, config.DebridPremiumize}, clock: true, held: map[string]bool{}},
		{name: "one rolling history", kinds: []string{config.DebridRealDebrid, config.DebridOffcloud}, clock: true, held: map[string]bool{}},
		{name: "no account", clock: true, held: map[string]bool{}},
		{name: "no clock, no authority", kinds: []string{config.DebridRealDebrid}, held: map[string]bool{}},
		{name: "a partial HTTP success", kinds: []string{config.DebridAllDebrid}, clock: true, held: map[string]bool{},
			listing: func(_ string, r *http.Request) (int, string) { return http.StatusPartialContent, obsEmpty[r.URL.Path] }},
		{name: "one bare object", kinds: []string{config.DebridAllDebrid}, clock: true, held: map[string]bool{heldHashB: true},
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
				held, proven := s.KeepHeld(keepReadContext(t.Context()), clock)
				if proven != tc.proven || !maps.Equal(held, tc.held) {
					t.Fatalf("proven %v, want %v; held %v, want %v", proven, tc.proven, held, tc.held)
				}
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
			held, proven := svc.KeepHeld(keepReadContext(t.Context()), obsClock)
			if proven != tc.proven || len(held) != 0 {
				t.Fatalf("proven %v, want %v; held %v", proven, tc.proven, held)
			}
		})
	}
}

var heldHashB = strings.Repeat("cd", 20)

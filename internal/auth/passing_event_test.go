package auth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plextv"
)

type passingPlexReply func(*http.Request) (*http.Response, error)

func (f passingPlexReply) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPassingNullResourcesDoNotRevokeViewer(t *testing.T) {
	s, _, clock := setup(t)
	ctx := context.Background()
	resources := `[{"clientIdentifier":"mid","provides":"server","ownerId":42}]`
	hc := &http.Client{Transport: passingPlexReply(func(r *http.Request) (*http.Response, error) {
		body := `{"id":300,"username":"kid"}`
		if r.URL.Path == "/api/v2/resources" {
			body = resources
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	c, err := plextv.New(plextv.Options{BaseURL: "https://example.invalid", HTTPClient: hc, Identity: plextv.Identity{Product: "Plex Media Server", ClientIdentifier: "mid"}})
	if err != nil {
		t.Fatal(err)
	}
	s.o.Validator = PlexTVValidator{Client: c, MachineID: "mid", ClaimedOwner: func() int64 { return 42 }}
	u, err := s.Authenticate(ctx, "home-user")
	if err != nil {
		t.Fatal(err)
	}
	good := resources
	clock.add(11 * time.Minute)
	resources = "null"
	_, _ = s.Authenticate(ctx, "home-user")
	resources = good
	clock.add(2 * time.Hour)
	if _, err := s.Authenticate(ctx, "home-user"); err != nil {
		var active int
		if e := s.db.QueryRow("SELECT active FROM auth_users WHERE id=?", u.ID).Scan(&active); e != nil {
			t.Fatal(e)
		}
		t.Fatalf("healthy recheck after null resources: %v, stored active=%d", err, active)
	}
}

func TestPassingMaintenancePageDoesNotRevokeAllFriends(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	hc := &http.Client{Transport: passingPlexReply(func(r *http.Request) (*http.Response, error) {
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader("<html><body>Service temporarily unavailable</body></html>"))}, nil
	})}
	c, err := plextv.New(plextv.Options{BaseURL: "https://example.invalid", HTTPClient: hc, Identity: plextv.Identity{Product: "Plex Media Server", ClientIdentifier: "mid"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{100, 101} {
		if s.ActivePlexUserByPlexID(id) == nil {
			t.Fatalf("fixture missing %d", id)
		}
	}
	if friends, err := c.Friends(ctx, "server-token"); err == nil {
		if err := s.SyncFriends(ctx, friends); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{100, 101} {
		if s.ActivePlexUserByPlexID(id) == nil {
			t.Errorf("maintenance page revoked friend %d", id)
		}
	}
}

func TestPassingIncompleteTokenRowDoesNotRevokeFriend(t *testing.T) {
	s, _, _ := setup(t)
	ctx := context.Background()
	hc := &http.Client{Transport: passingPlexReply(func(r *http.Request) (*http.Response, error) {
		body := "<MediaContainer/>"
		if r.URL.Path == "/api/v2/server/access_tokens" {
			body = `<tokens><token userID="100" token="alice-access"/><token userID="101" username="bob"/></tokens>`
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	c, err := plextv.New(plextv.Options{BaseURL: "https://example.invalid", HTTPClient: hc, Identity: plextv.Identity{Product: "Plex Media Server", ClientIdentifier: "mid"}})
	if err != nil {
		t.Fatal(err)
	}
	if friends, err := c.Friends(ctx, "server-token"); err == nil {
		if err := s.SyncFriends(ctx, friends); err != nil {
			t.Fatal(err)
		}
	}
	if s.ActivePlexUserByPlexID(101) == nil {
		t.Fatal("incomplete row revoked an existing friend")
	}
}

func TestObservedFriendRemovalNeedsConfirmation(t *testing.T) {
	s, _, c := setup(t)
	ctx := t.Context()
	alice := plextv.Friend{PlexID: 100, Token: "alice-access"}
	bob := plextv.Friend{PlexID: 101, Token: "bob-access"}
	observe := func(fs ...plextv.Friend) {
		t.Helper()
		if err := s.SyncObservedFriends(ctx, fs); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		if (s.ActivePlexUserByPlexID(101) != nil) != want {
			t.Fatalf("Bob active, want %v at %v", want, c.now())
		}
		if _, err := s.Authenticate(ctx, bob.Token); (err == nil) != want {
			t.Fatalf("Bob token, want access %v: %v", want, err)
		}
	}
	observe(alice)
	c.add(4 * time.Minute)
	observe(alice)
	check(true)
	observe(alice, bob)
	c.add(30 * time.Minute)
	observe(alice)
	check(true)
	c.add(30 * time.Minute)
	observe(alice)
	check(false)
	observe(alice, bob)
	check(true)
	id := s.ActivePlexUserByPlexID(101).ID
	if err := s.SetOwnerEnabled(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	check(false)
	observe(alice, bob)
	check(false)
}

func TestLegacyPlexRecheckRequiresProofAndOwnerConsent(t *testing.T) {
	for _, tc := range []struct {
		name            string
		enabled, shared bool
	}{
		{"restored", true, true}, {"removed", true, false}, {"paused", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, v, _ := setup(t)
			ctx := t.Context()
			u, err := s.Authenticate(ctx, "home-user")
			if err != nil {
				t.Fatal(err)
			}
			// Replay beta.1 after a downgrade. It leaves beta.2's marker alone.
			if _, err := s.db.Exec("UPDATE auth_users SET active=0, plex_shared=0 WHERE id=? AND origin=? AND is_owner=0 AND active=1", u.ID, originValidated); err != nil {
				t.Fatal(err)
			}
			if !tc.enabled {
				if err := s.SetOwnerEnabled(ctx, u.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			v.access["home-user"] = tc.shared
			restarted, err := New(ctx, s.db, Options{Validator: v})
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			got, err := restarted.Authenticate(ctx, "home-user")
			if tc.enabled && tc.shared {
				if err != nil || got.ID != u.ID {
					t.Fatalf("recheck failed: %v", err)
				}
				var marker int64
				if err := s.db.QueryRow("SELECT plex_recheck FROM auth_users WHERE id=?", u.ID).Scan(&marker); err != nil || marker != 0 {
					t.Fatalf("restored viewer marker=%d: %v", marker, err)
				}
			} else if err == nil {
				t.Fatal("reactivated without current share and owner consent")
			} else if tc.enabled {
				before := v.hasCalls.Load()
				again, err := New(ctx, s.db, Options{Validator: v})
				if err != nil {
					t.Fatal(err)
				}
				defer again.Close()
				if _, err := again.Authenticate(ctx, "home-user"); err == nil || v.hasCalls.Load() != before {
					t.Fatal("repeated a completed legacy check")
				}
			}
		})
	}
}

func TestResourceOmissionRecovers(t *testing.T) {
	for _, mode := range []string{"once", "twice", "paused", "sync"} {
		t.Run(mode, func(t *testing.T) {
			s, v, c := setup(t)
			ctx := t.Context()
			u, err := s.Authenticate(ctx, "home-user")
			if err != nil {
				t.Fatal(err)
			}
			check := func(want bool) {
				t.Helper()
				if _, err := s.Authenticate(ctx, "home-user"); (err == nil) != want {
					t.Fatalf("want access %v, got %v at %v", want, err, c.now())
				}
				if (s.ActivePlexUserByPlexID(300) != nil) != want {
					t.Fatalf("stored membership does not match %v", want)
				}
			}
			c.add(11 * time.Minute)
			v.access["home-user"] = false
			check(true)
			c.add(5 * time.Minute)
			if mode == "once" {
				v.access["home-user"] = true
				check(true)
				c.add(11 * time.Minute)
				v.access["home-user"] = false
				check(true)
				return
			}
			if mode == "sync" {
				if err = s.SyncObservedFriends(ctx, []plextv.Friend{{PlexID: 100, Token: "alice-access"}}); err != nil {
					t.Fatal(err)
				}
			}
			check(false)
			c.add(2 * time.Minute)
			check(false)
			if mode == "paused" {
				if err = s.SetOwnerEnabled(ctx, u.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			c.add(2 * time.Minute)
			v.access["home-user"] = true
			check(mode != "paused")
		})
	}
}

func TestOddRowsProtectOnlyMatchingMembers(t *testing.T) {
	for _, odd := range []plextv.Friend{{PlexID: 100}, {Token: "alice-access"}, {Username: "ALICE"}, {Email: "A@example.com"}, {UUID: "uuid-a"}} {
		s, _, c := setup(t)
		if _, err := s.db.Exec("UPDATE auth_users SET uuid='uuid-a' WHERE plex_id=100"); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := s.SyncObservedFriends(t.Context(), []plextv.Friend{odd, {Username: "unknown"}, {PlexID: 222, Token: "new-access"}}); err != nil {
				t.Fatal(err)
			}
			c.add(5 * time.Minute)
		}
		if _, err := s.Authenticate(t.Context(), "alice-access"); err != nil {
			t.Fatalf("lost matching member: %v", err)
		}
		if s.ActivePlexUserByPlexID(101) != nil || s.ActivePlexUserByPlexID(222) == nil {
			t.Fatal("odd row blocked unrelated membership changes")
		}
	}
}

func TestCorroboratedEmptyListRemovesLastFriend(t *testing.T) {
	s, _, c := setup(t)
	ctx := t.Context()
	if err := s.SyncFriends(ctx, []plextv.Friend{{PlexID: 100, Token: "alice-access"}}); err != nil {
		t.Fatal(err)
	}
	for n := range 2 {
		if err := s.SyncObservedFriends(ctx, []plextv.Friend{}); err != nil {
			t.Fatal(err)
		}
		due, err := s.FriendConfirmation(ctx)
		if err != nil || (n == 0 && !due.Equal(c.now().Add(5*time.Minute))) || (n == 1 && !due.IsZero()) {
			t.Fatalf("confirmation %v %v", due, err)
		}
		if (s.ActivePlexUserByPlexID(100) != nil) != (n == 0) {
			t.Fatal("incorrect last friend access")
		}
		c.add(5 * time.Minute)
	}
}

func TestMissingShareOnSecondDeviceUsesNegativeCache(t *testing.T) {
	s, v, c := setup(t)
	ctx := t.Context()
	if _, err := s.Authenticate(ctx, "home-user"); err != nil {
		t.Fatal(err)
	}
	v.accounts["second"] = v.accounts["home-user"]
	before, proofs := v.calls.Load(), v.hasCalls.Load()
	for range 50 {
		if _, err := s.Authenticate(ctx, "second"); err == nil {
			t.Fatal("unverified device admitted")
		}
		c.add(time.Second)
	}
	if v.calls.Load()-before != 1 || v.hasCalls.Load()-proofs != 1 {
		t.Fatalf("account calls %d, resource calls %d", v.calls.Load()-before, v.hasCalls.Load()-proofs)
	}
}
func TestPendingReinviteWithoutTokenCountsAsAbsence(t *testing.T) {
	s, _, c := setup(t)
	for n := range 2 {
		if err := s.SyncObservedFriends(t.Context(), []plextv.Friend{{PlexID: 100, Pending: true}}); err != nil {
			t.Fatal(err)
		}
		if (s.ActivePlexUserByPlexID(100) != nil) != (n == 0) {
			t.Fatal("wrong access during pending invitation")
		}
		c.add(5 * time.Minute)
	}
}

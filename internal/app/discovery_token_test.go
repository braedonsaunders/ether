package app

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
)

// The owner token must never be used as a friend's token, and all active Home
// members use the same authorized switch regardless of managed status.
func TestDiscoveryViewerToken(t *testing.T) {
	for _, tc := range []struct {
		name         string
		username     string
		owner, home  bool
		want         string
		unauthorized bool
	}{
		{"owner", "owner", true, false, "owner", false},
		{"managed", "kid", false, true, "member", false},
		{"home account", "spouse", false, true, "member", false},
		{"unverified guest", "", false, false, "", true},
		{"home guest", "", false, true, "member", false},
		{"friend", "friend", false, false, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := discoveryViewerToken(context.Background(), &core.User{Username: tc.username, IsOwner: tc.owner, PlexID: 42}, tc.home, "owner",
				func(_ context.Context, token string, id int64, pin string) (string, error) {
					calls++
					if token != "owner" || id != 42 || pin != "" {
						t.Fatal("invalid switch credentials")
					}
					return "member", nil
				})
			if got != tc.want || errors.Is(err, core.ErrUnauthorized) != tc.unauthorized {
				t.Fatalf("got %q, %v", got, err)
			}
			wantCalls := 0
			if !tc.owner && !tc.unauthorized {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("switch calls: %d", calls)
			}
		})
	}
}

// The account is there exactly where discoveryViewerToken gets a token, by what Plex
// answers without a PIN or without the owner.
func TestDiscoveryViewerAccount(t *testing.T) {
	for _, owner := range []bool{true, false} {
		for _, home := range []bool{true, false} {
			for _, token := range []string{"owner", ""} {
				for n := range 4 {
					id, pin := int64(42*(n%2)), n > 1
					u := &core.User{IsOwner: owner, PlexID: id}
					got, err := discoveryViewerToken(t.Context(), u, home, token,
						func(_ context.Context, owner string, _ int64, _ string) (string, error) {
							if owner == "" || pin {
								return "", plextv.ErrHomePINRequired
							}
							return "member", nil
						})
					account, connected := discoveryViewerAccount(u, home, pin, token)
					if connected != (err == nil && got != "") || connected && account != strconv.FormatInt(id, 10) {
						t.Errorf("%+v home=%v pin=%v token=%q: account %q, %v; token %q, %v", u, home, pin, token, account, connected, got, err)
					}
				}
			}
		}
	}
}

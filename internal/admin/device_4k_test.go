package admin_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMeDevices4K(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	viewerID, _ := local.CreateViewer(ctx, "viewer", "password-1234")
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	portal, _ := grants.Issue(ctx, viewerID, nil, "viewer-portal", core.Device{})
	saved := 0
	h := admin.NewHandler(admin.Deps{Config: newStore(t, nil), IdentityGrants: grants,
		Devices4K: func(_ context.Context, id int64) (admin.Devices4K, error) {
			if id != viewerID {
				t.Errorf("listed viewer %d", id)
			}
			return admin.Devices4K{Devices: []admin.Device4K{{ID: "phone"}}}, nil
		},
		SetDevice4K: func(_ context.Context, id int64, device string, _ bool) error {
			if id != viewerID {
				t.Errorf("changed viewer %d", id)
			}
			switch device {
			case "locked":
				return safety.ErrDevices4KOff
			case "theirs":
				return admin.ErrUnknownDevice4K
			}
			saved++
			return nil
		},
	})
	do := func(method, body, token string) int {
		r := req(method, "/ether/api/me/devices/4k", body)
		r.Header.Set("Authorization", "Bearer "+token)
		return serve(h, r).Code
	}
	for _, tc := range []struct {
		method, body, token string
		want                int
	}{
		{"GET", "", "", http.StatusUnauthorized},
		{"GET", "", portal, http.StatusOK},
		{"PUT", `{"id":"phone","allowed":true}`, "", http.StatusUnauthorized},
		{"PUT", `{"id":"phone","allowed":true}`, portal, http.StatusOK},
		{"PUT", `{"allowed":true}`, portal, http.StatusBadRequest},
		{"PUT", `{"id":"locked","allowed":true}`, portal, http.StatusForbidden},
		{"PUT", `{"id":"theirs","allowed":true}`, portal, http.StatusNotFound},
	} {
		if got := do(tc.method, tc.body, tc.token); got != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.body, got, tc.want)
		}
	}
	if saved != 1 {
		t.Errorf("saved %d times", saved)
	}
}

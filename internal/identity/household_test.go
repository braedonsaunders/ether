package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHouseholdPINIdentityChangesWithEveryPIN(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,origin,created_at,updated_at) VALUES(1,'local',0,0),(2,'local',0,0),(3,'local',0,0)`); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, members{db}, time.Hour, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	group, err := grants.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	current := func() string {
		t.Helper()
		v, pin, err := grants.HouseholdViewer(ctx, 1, 2)
		if err != nil || v == nil || v.ID != 2 {
			t.Fatalf("household viewer = %+v, %v", v, err)
		}
		return pin
	}
	if pin := current(); pin != "" {
		t.Fatalf("PIN identity without a PIN: %q", pin)
	}
	if _, err := grants.CheckHouseholdPIN(ctx, 2, "4321", "tv"); !errors.Is(err, core.ErrLivePINSetup) {
		t.Fatalf("check without a PIN: %v", err)
	}
	seen := map[string]bool{"": true}
	set := func(pin string) {
		t.Helper()
		if err := grants.SetProfilePIN(ctx, 2, &pin); err != nil {
			t.Fatal(err)
		}
		checked, err := grants.CheckHouseholdPIN(ctx, 2, pin, "tv")
		if err != nil || checked != current() || seen[checked] {
			t.Fatalf("PIN identity %q, current %q, seen before %v, err %v", checked, current(), seen[checked], err)
		}
		seen[checked] = true
	}
	set("4321")
	if _, err := grants.CheckHouseholdPIN(ctx, 2, "0000", "tv"); !errors.Is(err, core.ErrLivePINIncorrect) {
		t.Fatalf("wrong PIN: %v", err)
	}
	set("8765")
	// Removing the PIN and setting the same digits restarts its revision.
	if err := grants.SetProfilePIN(ctx, 2, nil); err != nil {
		t.Fatal(err)
	}
	if pin := current(); pin != "" {
		t.Fatalf("PIN identity after removal: %q", pin)
	}
	set("8765")

	list, err := grants.HouseholdMembers(ctx, 1)
	if err != nil || len(list) != 2 {
		t.Fatalf("members = %+v, %v", list, err)
	}
	if _, _, err := grants.HouseholdViewer(ctx, 1, 3); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("viewer outside the group: %v", err)
	}
	if err := grants.DeleteProfileGroup(ctx, group.ID, group.Revision); err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.HouseholdViewer(ctx, 1, 2); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("viewer after the group was deleted: %v", err)
	}
}

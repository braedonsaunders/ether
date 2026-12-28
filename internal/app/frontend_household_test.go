package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type householdViewers struct{}

func (householdViewers) ActiveUser(_ context.Context, id int64) (*core.User, error) {
	return &core.User{ID: id}, nil
}

// A server whose identities belong to an outside service switches no
// profiles, in Vela or in any other app.
func TestHouseholdProfilesFollowTheSwitcherConditions(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,username,origin,created_at,updated_at) VALUES(1,'bea','local',0,0),(2,'adam','local',0,0)`); err != nil {
		t.Fatal(err)
	}
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(db, householdViewers{}, time.Hour, nil, sealer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.SaveProfileGroup(ctx, identity.ProfileGroup{Name: "Family", ViewerIDs: []int64{1, 2}}); err != nil {
		t.Fatal(err)
	}
	own := surfaceIdentity{surface: "silo", grants: grants}
	if list, err := own.HouseholdMembers(ctx, 1); err != nil || len(list) != 2 {
		t.Fatalf("household = %+v, %v", list, err)
	}
	if v, err := own.HouseholdViewer(ctx, 1, 2, ""); err != nil || v.ID != 2 {
		t.Fatalf("member = %+v, %v", v, err)
	}
	outside := surfaceIdentity{surface: "silo", grants: grants, policy: core.FrontendHostPolicy{ExternalIdentity: true}}
	if list, err := outside.HouseholdMembers(ctx, 1); err != nil || len(list) != 0 {
		t.Fatalf("household with outside identity = %+v, %v", list, err)
	}
	if _, err := outside.HouseholdViewer(ctx, 1, 2, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("member with outside identity: %v", err)
	}
	if _, _, err := outside.OpenHouseholdProfile(ctx, 1, 2, "4321", "tv"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("PIN with outside identity: %v", err)
	}
}

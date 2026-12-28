package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func (s surfaceIdentity) ProfileSwitchingAvailable() bool {
	return s.surface == "vela" && !s.policy.ExternalIdentity && s.grants != nil && s.grants.ProfileSwitchingAvailable()
}

func (s surfaceIdentity) Profiles(ctx context.Context, credential string, d frontend.Device) (frontend.Profile, []frontend.Profile, error) {
	if !s.ProfileSwitchingAvailable() {
		return frontend.Profile{}, nil, core.ErrUnauthorized
	}
	return s.grants.Profiles(ctx, credential, d)
}

func (s surfaceIdentity) SwitchProfile(ctx context.Context, req frontend.ProfileSwitchRequest) (frontend.ProfileSwitchResult, error) {
	if !s.ProfileSwitchingAvailable() {
		return frontend.ProfileSwitchResult{}, core.ErrUnauthorized
	}
	return s.grants.SwitchProfile(ctx, req)
}

func (s surfaceIdentity) ProfileCredentialCanSignIn(ctx context.Context, access string, d frontend.Device) (bool, error) {
	if !s.ProfileSwitchingAvailable() {
		return true, nil
	}
	return s.grants.ProfileCredentialCanSignIn(ctx, access, d)
}

func (s surfaceIdentity) WatchProfileRevocation(scope string) (<-chan struct{}, func()) {
	if !s.ProfileSwitchingAvailable() {
		return nil, func() {}
	}
	return s.grants.WatchProfileRevocation(scope)
}

// householdAvailable applies the profile switcher's conditions: an outside
// service that owns identity also decides who is watching.
func (s surfaceIdentity) householdAvailable() bool {
	return !s.policy.ExternalIdentity && s.grants != nil && s.grants.ProfileSwitchingAvailable()
}

func (s surfaceIdentity) HouseholdMembers(ctx context.Context, viewer int64) ([]frontend.HouseholdMember, error) {
	if !s.householdAvailable() {
		return nil, nil
	}
	return s.grants.HouseholdMembers(ctx, viewer)
}

func (s surfaceIdentity) HouseholdViewer(ctx context.Context, anchor, target int64, approval string) (*core.Viewer, error) {
	if !s.householdAvailable() {
		return nil, core.ErrNotFound
	}
	return s.grants.HouseholdViewer(ctx, anchor, target, approval)
}

func (s surfaceIdentity) OpenHouseholdProfile(ctx context.Context, anchor, target int64, pin, device string) (string, time.Time, error) {
	if !s.householdAvailable() {
		return "", time.Time{}, core.ErrNotFound
	}
	return s.grants.OpenHouseholdProfile(ctx, anchor, target, pin, device)
}

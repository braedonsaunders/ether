package silo

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Silo signs in one account and picks a profile with X-Profile-Id, like a
// streaming household. Ether's viewer groups are that household: the
// signed-in viewer may act as the profiles its groups let it open. A profile
// with a PIN also needs X-Profile-Token, issued by verify-pin.

func (i *instance) householdIdentity() (frontend.HouseholdIdentity, bool) {
	h, ok := i.host.Identity.(frontend.HouseholdIdentity)
	return h, ok
}

// profileViewer applies X-Profile-Id to the signed-in viewer. The household
// is asked on every request, so an approval ends with the group or the PIN.
func (i *instance) profileViewer(r *http.Request, anchor *frontend.Viewer) (*frontend.Viewer, error) {
	profile := r.Header.Get("X-Profile-Id")
	if profile == "" || profile == i.viewerWireID(r.Context(), anchor.ID) {
		return anchor, nil
	}
	h, ok := i.householdIdentity()
	if !ok {
		return nil, errors.New("profile mismatch")
	}
	target, ok := i.householdTarget(r, profile)
	if !ok {
		return nil, errors.New("profile mismatch")
	}
	v, err := h.HouseholdViewer(r.Context(), anchor.ID, target, r.Header.Get("X-Profile-Token"))
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("profile mismatch")
	}
	return v, nil
}

func (i *instance) householdTarget(r *http.Request, profile string) (int64, bool) {
	native, err := i.nativeID(r.Context(), "viewer", profile)
	if err != nil {
		return 0, false
	}
	target, err := strconv.ParseInt(native, 10, 64)
	return target, err == nil && target > 0
}

// anchorViewer resolves the signed-in account without X-Profile-Id. The
// profile picker and its PIN prompt use it, so they still work when the
// profile chosen before may no longer be used.
func (i *instance) anchorViewer(r *http.Request) (*frontend.Viewer, error) {
	r = r.Clone(r.Context())
	r.Header.Del("X-Profile-Id")
	v, _, err := i.viewer(r)
	if err == nil && v == nil {
		err = frontend.ErrUnauthorized
	}
	return v, err
}

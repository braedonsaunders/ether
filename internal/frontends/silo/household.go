package silo

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// Silo signs in one account and picks a profile with X-Profile-Id, like a
// streaming household. Ether's viewer groups are that household: the
// signed-in viewer may act as any viewer sharing a group with it. A profile
// with a PIN also needs X-Profile-Token, issued by verify-pin.

const householdProofTTL = 30 * 24 * time.Hour

type householdProof struct {
	anchor, target int64
	pin            string // identity of the PIN that was checked
	expires        time.Time
}

type householdState struct {
	mu     sync.Mutex
	proofs map[string]householdProof
}

var households sync.Map // instance id -> *householdState

func (i *instance) household() *householdState {
	s, _ := households.LoadOrStore(i, &householdState{proofs: map[string]householdProof{}})
	return s.(*householdState)
}

func (i *instance) householdIdentity() (frontend.HouseholdIdentity, bool) {
	h, ok := i.host.Identity.(frontend.HouseholdIdentity)
	return h, ok
}

// profileViewer applies X-Profile-Id to the signed-in viewer.
func (i *instance) profileViewer(r *http.Request, anchor *frontend.Viewer) (*frontend.Viewer, error) {
	profile := r.Header.Get("X-Profile-Id")
	if profile == "" || profile == i.viewerWireID(r.Context(), anchor.ID) {
		return anchor, nil
	}
	h, ok := i.householdIdentity()
	if !ok {
		return nil, errors.New("profile mismatch")
	}
	native, err := i.nativeID(r.Context(), "viewer", profile)
	if err != nil {
		return nil, errors.New("profile mismatch")
	}
	target, err := strconv.ParseInt(native, 10, 64)
	if err != nil || target <= 0 {
		return nil, errors.New("profile mismatch")
	}
	// Membership and PIN are read on every request, so leaving the group, or
	// changing or removing the PIN, ends an earlier approval at once.
	v, pin, err := h.HouseholdViewer(r.Context(), anchor.ID, target)
	if err != nil || v == nil {
		return nil, errors.New("profile mismatch")
	}
	if pin != "" && !i.householdProofValid(r.Header.Get("X-Profile-Token"), anchor.ID, target, pin) {
		return nil, errors.New("profile PIN required")
	}
	return v, nil
}

func (i *instance) householdProofValid(token string, anchor, target int64, pin string) bool {
	if token == "" {
		return false
	}
	s := i.household()
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.proofs[token]
	if !ok || time.Now().After(p.expires) {
		delete(s.proofs, token)
		return false
	}
	if p.anchor != anchor || p.target != target {
		return false
	}
	if p.pin != pin {
		delete(s.proofs, token)
		return false
	}
	return true
}

func (i *instance) issueHouseholdProof(anchor, target int64, pin string) (string, time.Time) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	token := hex.EncodeToString(b)
	expires := time.Now().Add(householdProofTTL)
	s := i.household()
	s.mu.Lock()
	for k, p := range s.proofs {
		if time.Now().After(p.expires) {
			delete(s.proofs, k)
		}
	}
	s.proofs[token] = householdProof{anchor: anchor, target: target, pin: pin, expires: expires}
	s.mu.Unlock()
	return token, expires
}

// anchorViewer resolves the signed-in account without X-Profile-Id.
func (i *instance) anchorViewer(r *http.Request) (*frontend.Viewer, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Del("X-Profile-Id")
	v, _, err := i.viewer(r2)
	if err != nil || v == nil {
		return nil, frontend.ErrUnauthorized
	}
	return v, nil
}

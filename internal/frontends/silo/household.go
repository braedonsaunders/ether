package silo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Silo signs in one account and picks a profile with X-Profile-Id, like a
// streaming household. Ether's viewer groups are that household: the
// signed-in viewer may act as any viewer sharing a group with it. A profile
// with a PIN also needs X-Profile-Token, issued by verify-pin.

const householdProofTTL = 30 * 24 * time.Hour

type householdProof struct {
	anchor, target int64
	expires        time.Time
}

type householdState struct {
	mu      sync.Mutex
	proofs  map[string]householdProof
	members map[int64]householdMembers
}

type householdMembers struct {
	list []frontend.Profile
	at   time.Time
}

var households sync.Map // instance id -> *householdState

func (i *instance) household() *householdState {
	s, _ := households.LoadOrStore(i, &householdState{proofs: map[string]householdProof{}, members: map[int64]householdMembers{}})
	return s.(*householdState)
}

func (i *instance) householdIdentity() (frontend.HouseholdIdentity, bool) {
	h, ok := i.host.Identity.(frontend.HouseholdIdentity)
	return h, ok
}

// householdMembers lists anchor's profiles, cached briefly per anchor.
func (i *instance) householdMembers(ctx context.Context, anchor int64) ([]frontend.Profile, error) {
	h, ok := i.householdIdentity()
	if !ok {
		return nil, errors.New("household unavailable")
	}
	s := i.household()
	s.mu.Lock()
	cached, found := s.members[anchor]
	s.mu.Unlock()
	if found && time.Since(cached.at) < 30*time.Second {
		return cached.list, nil
	}
	list, err := h.HouseholdMembers(ctx, anchor)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.members[anchor] = householdMembers{list: list, at: time.Now()}
	s.mu.Unlock()
	return list, nil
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
	members, err := i.householdMembers(r.Context(), anchor.ID)
	if err != nil {
		return nil, err
	}
	var member *frontend.Profile
	for k := range members {
		if members[k].ID == target {
			member = &members[k]
		}
	}
	if member == nil {
		return nil, errors.New("profile mismatch")
	}
	if member.PINRequired && !i.householdProofValid(r.Header.Get("X-Profile-Token"), anchor.ID, target) {
		return nil, errors.New("profile PIN required")
	}
	v, err := h.HouseholdViewer(r.Context(), anchor.ID, target)
	if err != nil || v == nil {
		return nil, errors.New("profile mismatch")
	}
	return v, nil
}

func (i *instance) householdProofValid(token string, anchor, target int64) bool {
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
	return p.anchor == anchor && p.target == target
}

func (i *instance) issueHouseholdProof(anchor, target int64) (string, time.Time) {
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
	s.proofs[token] = householdProof{anchor: anchor, target: target, expires: expires}
	s.mu.Unlock()
	return token, expires
}

// anchorViewer resolves the signed-in account without X-Profile-Id.
func (i *instance) anchorViewer(r *http.Request) (*frontend.Viewer, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Del("X-Profile-Id")
	v, _, err := i.viewer(r2)
	if err != nil || v == nil {
		return nil, core.ErrUnauthorized
	}
	return v, nil
}

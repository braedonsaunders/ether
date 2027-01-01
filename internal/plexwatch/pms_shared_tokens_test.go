package plexwatch

import (
	"context"
	"errors"
	"testing"
)

func TestFetchTokensEnableBoth(t *testing.T) {
	h := newPMSHarness(t)
	srv, pms := h.server("m1", 1, pmsSend|pmsReceive)
	pms.mu.Lock()
	pms.names[2] = "Kid"
	pms.names[3] = "alice-display"
	pms.names[4] = "missing-user"
	pms.names[5] = "bad-token-user"
	pms.tokens["tok-kid"] = 2
	pms.tokens["tok-alice"] = 3
	pms.mu.Unlock()

	// Unconfigured SharedTokens returns sentinel error.
	if _, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID); !errors.Is(err, ErrPMSSharedTokensUnavailable) {
		t.Fatalf("expected ErrPMSSharedTokensUnavailable, got %v", err)
	}

	// Map 4 non-owner viewers on Plex -> Ether (direction = 2).
	for _, tc := range []struct {
		acct int64
		user int64
	}{
		{2, 20}, // matched by PlexID
		{3, 30}, // matched by Username (case-insensitive)
		{4, 40}, // missing from plex.tv response
		{5, 50}, // present on plex.tv, rejected by PMS /library/sections
	} {
		if _, err := h.svc.MapAccount(h.ctx, srv.ID, tc.acct, PMSMappingInput{
			UserID:    tc.user,
			Direction: pmsReceive,
			Interval:  10,
		}); err != nil {
			t.Fatalf("map account %d: %v", tc.acct, err)
		}
	}

	// Also map account 2's token manually first to verify Already is counted if already Both.
	var gotMachine, gotOwnerToken string
	h.svc.sharedTokens = func(_ context.Context, machineID, ownerToken string) ([]PMSSharedToken, error) {
		gotMachine, gotOwnerToken = machineID, ownerToken
		return []PMSSharedToken{
			{PlexID: 2, Username: "other-name", Token: "tok-kid"},
			{PlexID: 999, Username: "ALICE-DISPLAY", Token: "tok-alice"},
			{PlexID: 5, Username: "bad-token-user", Token: "tok-rejected"},
		}, nil
	}

	res, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("FetchTokensEnableBoth: %v", err)
	}
	if gotMachine != "m1" || gotOwnerToken != "owner-m1" {
		t.Fatalf("unexpected lookup args: machine=%q token=%q", gotMachine, gotOwnerToken)
	}
	if res.Updated != 2 || res.Already != 0 || res.Missing != 1 || res.Failed != 1 {
		t.Fatalf("unexpected summary: %+v", res)
	}

	byAcct := map[int64]PMSMapping{}
	for _, m := range res.Server.Viewers {
		byAcct[m.AccountID] = m
	}
	for _, id := range []int64{2, 3} {
		m := byAcct[id]
		if m.Direction != (pmsSend|pmsReceive) || !m.CanSend {
			t.Fatalf("account %d expected Both+CanSend, got dir=%d canSend=%v", id, m.Direction, m.CanSend)
		}
	}
	if m := byAcct[4]; m.Direction != pmsReceive || m.CanSend {
		t.Fatalf("account 4 expected Plex->Ether without send, got dir=%d canSend=%v", m.Direction, m.CanSend)
	}
	if m := byAcct[5]; m.Direction != pmsReceive || m.CanSend {
		t.Fatalf("account 5 expected Plex->Ether after rejected token, got dir=%d canSend=%v", m.Direction, m.CanSend)
	}

	// Second run counts the two updated accounts as Already.
	res2, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("second FetchTokensEnableBoth: %v", err)
	}
	if res2.Updated != 0 || res2.Already != 2 || res2.Missing != 1 || res2.Failed != 1 {
		t.Fatalf("unexpected second summary: %+v", res2)
	}
}

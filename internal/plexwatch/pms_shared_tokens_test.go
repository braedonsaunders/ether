package plexwatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFetchTokensEnableBoth(t *testing.T) {
	h := newPMSHarness(t)
	pms, srv := h.server("m1", 1, pmsSend|pmsReceive)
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
		{2, 20}, // matched by exact PlexID
		{3, 30}, // name matches alice-display, but PlexID 999 conflicts -> must NOT match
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

	// Map an Off viewer (direction = 0) and confirm FetchTokensEnableBoth leaves it Off.
	pms.mu.Lock()
	pms.names[6] = "off-user"
	pms.tokens["tok-off"] = 6
	pms.mu.Unlock()
	if _, err := h.svc.MapAccount(h.ctx, srv.ID, 6, PMSMappingInput{
		UserID:    60,
		Direction: 0,
		Interval:  10,
	}); err != nil {
		t.Fatalf("map off account: %v", err)
	}

	var gotMachine, gotOwnerToken string
	h.svc.sharedTokens = func(_ context.Context, machineID, ownerToken string) ([]PMSSharedToken, error) {
		gotMachine, gotOwnerToken = machineID, ownerToken
		return []PMSSharedToken{
			{PlexID: 2, Username: "other-name", Token: "tok-kid"},
			{PlexID: 999, Username: "ALICE-DISPLAY", Token: "tok-alice"},
			{PlexID: 5, Username: "bad-token-user", Token: "tok-rejected"},
			{PlexID: 6, Username: "off-user", Token: "tok-off"},
		}, nil
	}

	res, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("FetchTokensEnableBoth: %v", err)
	}
	if gotMachine != "m1" || gotOwnerToken != "owner-m1" {
		t.Fatalf("unexpected lookup args: machine=%q token=%q", gotMachine, gotOwnerToken)
	}
	if res.Updated != 1 || res.Already != 0 || res.Missing != 2 || res.Failed != 1 {
		t.Fatalf("unexpected summary: %+v", res)
	}

	byAcct := map[int64]PMSMapping{}
	for _, m := range res.Server.Viewers {
		byAcct[m.AccountID] = m
	}
	if m := byAcct[2]; m.Direction != (pmsSend|pmsReceive) || !m.CanSend {
		t.Fatalf("account 2 expected Both+CanSend, got dir=%d canSend=%v", m.Direction, m.CanSend)
	}
	for _, id := range []int64{3, 4} {
		if m := byAcct[id]; m.Direction != pmsReceive || m.CanSend {
			t.Fatalf("account %d expected Plex->Ether without send, got dir=%d canSend=%v", id, m.Direction, m.CanSend)
		}
	}
	if m := byAcct[5]; m.Direction != pmsReceive || m.CanSend {
		t.Fatalf("account 5 expected Plex->Ether after rejected token, got dir=%d canSend=%v", m.Direction, m.CanSend)
	}
	if m := byAcct[6]; m.Direction != 0 || m.CanSend {
		t.Fatalf("account 6 expected Off untouched, got dir=%d canSend=%v", m.Direction, m.CanSend)
	}

	// Second run counts account 2 as Already.
	res2, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("second FetchTokensEnableBoth: %v", err)
	}
	if res2.Updated != 0 || res2.Already != 1 || res2.Missing != 2 || res2.Failed != 1 {
		t.Fatalf("unexpected second summary: %+v", res2)
	}

	// If account 2 is marked account_token with a future per-viewer backoff (next_allowed),
	// re-running still refreshes its token and clears the problem and backoff.
	futureNS := h.clock.Now().Add(3600 * 1e9).UnixNano()
	if _, err := h.svc.db.ExecContext(h.ctx, `UPDATE plexwatch_pms_viewer SET problem='account_token', next_allowed=?, failures=2 WHERE server_id=? AND account_id=2`, futureNS, srv.ID); err != nil {
		t.Fatalf("mark account_token: %v", err)
	}
	res3, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("third FetchTokensEnableBoth: %v", err)
	}
	if res3.Updated != 1 || res3.Already != 0 {
		t.Fatalf("expected account 2 refreshed, got %+v", res3)
	}
	for _, m := range res3.Server.Viewers {
		if m.AccountID == 2 && m.Problem != "" {
			t.Fatalf("expected account 2 problem cleared, got %q", m.Problem)
		}
	}

	// HTTP 429 sets rate_limited on active rows, preserves account_token, and leaves Off rows untouched.
	origTransport := h.svc.http.Transport
	h.svc.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/library/sections" {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"120"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		if origTransport != nil {
			return origTransport.RoundTrip(req)
		}
		return http.DefaultTransport.RoundTrip(req)
	})
	defer func() { h.svc.http.Transport = origTransport }()
	if _, err := h.svc.db.ExecContext(h.ctx, `UPDATE plexwatch_pms_viewer SET problem='account_token' WHERE server_id=? AND account_id=2`, srv.ID); err != nil {
		t.Fatalf("mark account_token for 429 test: %v", err)
	}
	res4, err := h.svc.FetchTokensEnableBoth(h.ctx, srv.ID)
	if err != nil {
		t.Fatalf("429 FetchTokensEnableBoth: %v", err)
	}
	if res4.Failed == 0 {
		t.Fatalf("expected at least one failed validation on 429, got %+v", res4)
	}
	for _, m := range res4.Server.Viewers {
		if m.AccountID == 2 && m.Problem != "account_token" {
			t.Fatalf("expected account 2 to preserve account_token on 429, got %q", m.Problem)
		}
		if m.AccountID == 6 && m.Problem != "" {
			t.Fatalf("expected Off account 6 to stay clean on 429, got %q", m.Problem)
		}
		if m.AccountID == 5 && m.Problem != "rate_limited" {
			t.Fatalf("expected active account 5 marked rate_limited on 429, got %q", m.Problem)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

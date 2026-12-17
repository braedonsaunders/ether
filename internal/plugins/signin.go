package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
)

const signInPrefix = "/ether/sign-in/"

type signInCallKey struct{}

var ErrSignInUnavailable = frontend.ErrIdentityUnavailable

type SignInIdentity = signinwire.SignInIdentity

func (m *Manager) VerifySignIn(ctx context.Context, pluginID, username, password string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "verify", signinwire.SignInVerifyRequest{Username: username, Password: password})
}

func (m *Manager) LookupSignIn(ctx context.Context, pluginID, externalID string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "lookup", signinwire.SignInLookupRequest{ExternalID: externalID})
}

func (m *Manager) FindSignIn(ctx context.Context, pluginID, username string) (SignInIdentity, error) {
	return m.signIn(ctx, pluginID, "find", signinwire.SignInFindRequest{Username: username})
}

// StartSignIn begins a browser redirect sign-in with a sign_in_redirect plugin.
func (m *Manager) StartSignIn(ctx context.Context, pluginID string, req signinwire.SignInStartRequest) (signinwire.SignInStartResponse, error) {
	var result signinwire.SignInStartResponse
	if err := m.signInCall(ctx, pluginID, "start", req, &result); err != nil {
		return result, err
	}
	if len(result.RedirectURL) > 8<<10 || len(result.Data) > 16<<10 {
		return signinwire.SignInStartResponse{}, ErrSignInUnavailable
	}
	return result, nil
}

// CompleteSignIn turns the provider's answer into the signed-in account.
func (m *Manager) CompleteSignIn(ctx context.Context, pluginID string, req signinwire.SignInCompleteRequest) (signinwire.SignInCompleteResponse, error) {
	var result signinwire.SignInCompleteResponse
	if err := m.signInCall(ctx, pluginID, "complete", req, &result); err != nil {
		return result, err
	}
	if !validIdentity(result.SignInIdentity) || len(result.Username) > 128 || len(result.SignOutURL) > 8<<10 {
		return signinwire.SignInCompleteResponse{}, ErrSignInUnavailable
	}
	return result, nil
}

// LogoutSignIn forwards a provider's sign-out notification and returns the
// accounts whose sessions end.
func (m *Manager) LogoutSignIn(ctx context.Context, pluginID string, req signinwire.SignInLogoutRequest) ([]string, error) {
	var result signinwire.SignInLogoutResponse
	if err := m.signInCall(ctx, pluginID, "logout", req, &result); err != nil {
		return nil, err
	}
	if len(result.ExternalIDs) > 100 {
		return nil, ErrSignInUnavailable
	}
	return result.ExternalIDs, nil
}

func (m *Manager) signIn(ctx context.Context, pluginID, route string, input any) (SignInIdentity, error) {
	var result SignInIdentity
	if err := m.signInCall(ctx, pluginID, route, input, &result); err != nil {
		return SignInIdentity{}, err
	}
	if !validIdentity(result) {
		return SignInIdentity{}, ErrSignInUnavailable
	}
	return result, nil
}

func validIdentity(id SignInIdentity) bool {
	return len(id.ExternalID) <= 1024 && (!id.Active || strings.TrimSpace(id.ExternalID) != "")
}

func (m *Manager) signInCall(ctx context.Context, pluginID, route string, input, output any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return ErrSignInUnavailable
	}
	ctx = context.WithValue(ctx, signInCallKey{}, true)
	resp, err := m.Call(ctx, pluginID, Request{Method: http.MethodPost, Path: signInPrefix + route, Body: body})
	if err != nil || resp.Status != http.StatusOK || json.Unmarshal(resp.Body, output) != nil {
		return ErrSignInUnavailable
	}
	return nil
}

func (m *Manager) SignInEnabled(ctx context.Context, id string) (bool, error) {
	record, err := m.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && record.Enabled && !record.Shadow && record.Manifest.HasCapability(CapSignIn), err
}

// RedirectSignInEnabled reports whether the plugin signs people in through a
// browser redirect.
func (m *Manager) RedirectSignInEnabled(ctx context.Context, id string) bool {
	record, err := m.Get(ctx, id)
	return err == nil && record.Enabled && !record.Shadow && record.Manifest.HasCapability(CapSignIn) && record.Manifest.HasCapability(CapSignInRedirect)
}

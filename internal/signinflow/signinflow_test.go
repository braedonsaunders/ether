package signinflow

import (
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
)

func portal() Flow { return Flow{PluginID: "ether.oidc", Purpose: PurposePortal, Return: "/ether/me"} }

func cookieOf(p Pending) func(string) string {
	return func(key string) string {
		if key == p.CookieKey {
			return p.Binding
		}
		return ""
	}
}

func TestFlowIsSingleUseAndBoundToItsBrowser(t *testing.T) {
	s := New()
	p, err := s.Begin(portal())
	if err != nil {
		t.Fatal(err)
	}
	s.Attach(p.State, "data")
	f, data, handle, err := s.Claim(p.State, cookieOf(p))
	if err != nil || data != "data" || f.PluginID != "ether.oidc" {
		t.Fatalf("claim: %v %q %+v", err, data, f)
	}
	if _, _, _, err := s.Claim(p.State, cookieOf(p)); !errors.Is(err, ErrExpired) {
		t.Fatalf("state claimed twice: %v", err)
	}
	want := Result{SignInIdentity: signinwire.SignInIdentity{Active: true, ExternalID: "x"}}
	s.Finish(handle, want, nil)
	if _, _, err := s.Take(handle, "wrong", PurposePortal, 0); !errors.Is(err, ErrRejected) {
		t.Fatalf("taken without the binding: %v", err)
	}
	if _, _, err := s.Take(handle, p.Binding, PurposeOwner, 0); !errors.Is(err, ErrExpired) {
		t.Fatalf("taken for another purpose: %v", err)
	}
	got, _, err := s.Take(handle, p.Binding, PurposePortal, 0)
	if err != nil || got.ExternalID != "x" {
		t.Fatalf("take: %v %+v", err, got)
	}
	if _, _, err := s.Take(handle, p.Binding, PurposePortal, 0); !errors.Is(err, ErrExpired) {
		t.Fatalf("handle redeemed twice: %v", err)
	}
}

func TestCallbackFromAnotherBrowserIsRefused(t *testing.T) {
	s := New()
	p, _ := s.Begin(portal())
	if _, _, _, err := s.Claim(p.State, func(string) string { return "other" }); !errors.Is(err, ErrRejected) {
		t.Fatalf("claim from another browser: %v", err)
	}
	// The owning browser learns the refusal through its handle; there is no
	// second try with the same state.
	if _, _, _, err := s.Claim(p.State, cookieOf(p)); !errors.Is(err, ErrExpired) {
		t.Fatalf("state reused after a refusal: %v", err)
	}
}

func TestFlowsExpireAndAreBounded(t *testing.T) {
	s := New()
	now := time.Now()
	s.now = func() time.Time { return now }
	p, _ := s.Begin(portal())
	now = now.Add(FlowTTL)
	if _, _, _, err := s.Claim(p.State, cookieOf(p)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired flow claimed: %v", err)
	}
	for i := 0; i < maxFlows; i++ {
		if _, err := s.Begin(portal()); err != nil {
			t.Fatalf("begin %d: %v", i, err)
		}
	}
	if _, err := s.Begin(portal()); !errors.Is(err, ErrBusy) {
		t.Fatalf("unbounded flows: %v", err)
	}
}

func TestBeginRefusesUnsafeFlows(t *testing.T) {
	s := New()
	for name, f := range map[string]Flow{
		"other site":     {PluginID: "p", Purpose: PurposePortal, Return: "//evil.example.com"},
		"absolute URL":   {PluginID: "p", Purpose: PurposePortal, Return: "https://evil.example.com"},
		"no plugin":      {Purpose: PurposePortal, Return: "/ether/me"},
		"link no viewer": {PluginID: "p", Purpose: PurposeLink, Return: "/ether/me"},
		"viewer on sign": {PluginID: "p", Purpose: PurposeOwner, ViewerID: 3, Return: "/ether/"},
		"unknown":        {PluginID: "p", Purpose: "other", Return: "/ether/"},
	} {
		if _, err := s.Begin(f); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

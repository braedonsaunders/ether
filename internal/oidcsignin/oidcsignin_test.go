package oidcsignin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeProvider is a minimal OpenID provider: discovery, keys and a token
// endpoint that enforces PKCE, the redirect URI and client authentication.
type fakeProvider struct {
	t      *testing.T
	srv    *httptest.Server
	key    *rsa.PrivateKey
	secret string

	mu    sync.Mutex
	codes map[string]pendingCode
	// claims edits the next ID token's claims.
	claims func(map[string]any)
	// signKey, when set, signs ID tokens with a key the JWKS doesn't hold.
	signKey *rsa.PrivateKey
}

type pendingCode struct {
	challenge, redirect, nonce string
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{t: t, key: key, secret: "client-secret", codes: map[string]pendingCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.issuer(),
			"authorization_endpoint":                p.srv.URL + "/authorize",
			"token_endpoint":                        p.srv.URL + "/token",
			"jwks_uri":                              p.srv.URL + "/jwks",
			"end_session_endpoint":                  p.srv.URL + "/logout?tenant=main",
			"code_challenge_methods_supported":      []string{"S256"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", p.token)
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakeProvider) issuer() string { return p.srv.URL }

func (p *fakeProvider) settings() Settings {
	return Settings{Issuer: p.issuer(), ClientID: "ether", ClientSecret: p.secret}
}

// approve stands in for the person signing in at the provider: it checks
// the authorization request and returns a code for it.
func (p *fakeProvider) approve(t *testing.T, authURL string) (state, code string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("authorization request lacks PKCE S256: %s", authURL)
	}
	if q.Get("nonce") == "" || q.Get("state") == "" || q.Get("client_id") != "ether" || q.Get("response_type") != "code" {
		t.Fatalf("authorization request lacks nonce, state, client or code flow: %s", authURL)
	}
	if !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
		t.Fatalf("scope = %q, want openid", q.Get("scope"))
	}
	code = "code-" + q.Get("state")[:8]
	p.mu.Lock()
	p.codes[code] = pendingCode{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce")}
	p.mu.Unlock()
	return q.Get("state"), code
}

func (p *fakeProvider) sign(claims map[string]any, key *rsa.PrivateKey) string {
	p.t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		p.t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		p.t.Fatal(err)
	}
	return raw
}

func (p *fakeProvider) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != "ether" || secret != p.secret {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		return
	}
	p.mu.Lock()
	pending, ok := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code"))
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != pending.challenge || r.PostForm.Get("redirect_uri") != pending.redirect {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	claims := map[string]any{
		"iss":                p.issuer(),
		"sub":                "user-1",
		"aud":                "ether",
		"exp":                time.Now().Add(5 * time.Minute).Unix(),
		"iat":                time.Now().Unix(),
		"nonce":              pending.nonce,
		"sid":                "session-1",
		"preferred_username": "alice",
		"email":              "alice@example.com",
		"email_verified":     true,
		"groups":             []string{"media", "family"},
	}
	if p.claims != nil {
		p.claims(claims)
	}
	key := p.key
	if p.signKey != nil {
		key = p.signKey
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": p.sign(claims, key), "expires_in": 300})
}

// kept is the starting browser's cookie jar: it holds the binding under
// the started flow's cookie key and nothing else.
func kept(st Started) func(string) string {
	return func(key string) string {
		if key == st.CookieKey {
			return st.Binding
		}
		return ""
	}
}

const redirect = "https://ether.example.com/ether/api/auth/oidc/callback"

func portalFlow() Flow { return Flow{Purpose: PurposePortal, Return: "/ether/me"} }

// signIn runs a flow to its callback and returns the redemption inputs.
func signIn(t *testing.T, p *fakeProvider, c *Client, f Flow) (Started, string, error) {
	t.Helper()
	ctx := context.Background()
	st, err := c.Start(ctx, p.settings(), redirect, f)
	if err != nil {
		t.Fatal(err)
	}
	state, code := p.approve(t, st.AuthURL)
	if state != st.State {
		t.Fatal("the state in the authorization URL must be the one returned")
	}
	got, handle, err := c.Callback(ctx, p.settings(), state, kept(st), code, "")
	if handle != "" && got != f {
		t.Fatalf("callback flow = %+v, want %+v", got, f)
	}
	return st, handle, err
}

func TestSignInVerifiesAndReleasesOnceToTheStartingBrowser(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	st, handle, err := signIn(t, p, c, portalFlow())
	if err != nil {
		t.Fatal(err)
	}
	if handle == "" || handle == st.State || st.Binding == "" || st.Binding == st.State || st.Binding == handle {
		t.Fatal("state, binding and handle must be distinct")
	}
	if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposeOwner, 0); !errors.Is(err, ErrExpired) {
		t.Fatalf("take for another purpose = %v, want ErrExpired", err)
	}
	if _, _, err := c.Take(handle, "", p.settings(), PurposePortal, 0); !errors.Is(err, ErrRejected) {
		t.Fatalf("take without the browser binding = %v, want ErrRejected", err)
	}
	id, f, err := c.Take(handle, st.Binding, p.settings(), PurposePortal, 0)
	if err != nil {
		t.Fatal(err)
	}
	if id.Subject != SubjectFor(p.issuer(), "user-1") || id.Display != "alice" || !id.EmailVerified ||
		id.SessionID != "session-1" || id.IDToken == "" || len(id.Groups) != 2 || f.Return != "/ether/me" {
		t.Fatalf("identity = %+v flow = %+v", id, f)
	}
	if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposePortal, 0); !errors.Is(err, ErrExpired) {
		t.Fatalf("second take = %v, want ErrExpired", err)
	}
}

func TestCallbackIsSingleUseAndBoundToTheStartingBrowser(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	st, err := c.Start(ctx, p.settings(), redirect, portalFlow())
	if err != nil {
		t.Fatal(err)
	}
	state, code := p.approve(t, st.AuthURL)
	if _, _, err := c.Callback(ctx, p.settings(), state, func(string) string { return "someone-else" }, code, ""); !errors.Is(err, ErrRejected) {
		t.Fatalf("callback from another browser = %v, want ErrRejected", err)
	}
	if _, _, err := c.Callback(ctx, p.settings(), state, kept(st), code, ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("replayed state = %v, want ErrExpired", err)
	}
	if _, _, err := c.Callback(ctx, p.settings(), "unknown", kept(st), code, ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("unknown state = %v, want ErrExpired", err)
	}
}

func TestIDTokenMustVerify(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*fakeProvider){
		"nonce":    func(p *fakeProvider) { p.claims = func(c map[string]any) { c["nonce"] = "replayed" } },
		"no nonce": func(p *fakeProvider) { p.claims = func(c map[string]any) { delete(c, "nonce") } },
		"audience": func(p *fakeProvider) { p.claims = func(c map[string]any) { c["aud"] = "another-client" } },
		"issuer":   func(p *fakeProvider) { p.claims = func(c map[string]any) { c["iss"] = "https://auth.example.com" } },
		"expired": func(p *fakeProvider) {
			p.claims = func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }
		},
		"signature": func(p *fakeProvider) { p.signKey = other },
		"subject":   func(p *fakeProvider) { p.claims = func(c map[string]any) { c["sub"] = " " } },
	} {
		t.Run(name, func(t *testing.T) {
			p := newFakeProvider(t)
			edit(p)
			c := New(p.srv.Client())
			st, handle, err := signIn(t, p, c, portalFlow())
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("callback = %v, want ErrRejected", err)
			}
			if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposePortal, 0); !errors.Is(err, ErrRejected) {
				t.Fatalf("take = %v, want ErrRejected", err)
			}
		})
	}
}

func TestPKCEVerifierIsRequired(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	st, err := c.Start(ctx, p.settings(), redirect, portalFlow())
	if err != nil {
		t.Fatal(err)
	}
	state, code := p.approve(t, st.AuthURL)
	// A code issued for another challenge (an intercepted code) fails the
	// exchange because only the starting flow knows the verifier.
	p.mu.Lock()
	pc := p.codes[code]
	pc.challenge = "not-the-challenge"
	p.codes[code] = pc
	p.mu.Unlock()
	if _, _, err := c.Callback(ctx, p.settings(), state, kept(st), code, ""); !errors.Is(err, ErrRejected) {
		t.Fatalf("callback = %v, want ErrRejected", err)
	}
}

func TestProviderErrorsEndTheFlow(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	for providerError, want := range map[string]error{"access_denied": ErrCancelled, "login_required": ErrCancelled, "server_error": ErrRejected} {
		st, err := c.Start(ctx, p.settings(), redirect, portalFlow())
		if err != nil {
			t.Fatal(err)
		}
		_, handle, err := c.Callback(ctx, p.settings(), st.State, kept(st), "", providerError)
		if !errors.Is(err, want) {
			t.Fatalf("%s: callback = %v, want %v", providerError, err, want)
		}
		if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposePortal, 0); !errors.Is(err, want) {
			t.Fatalf("%s: take = %v, want %v", providerError, err, want)
		}
	}
}

func TestChangedSettingsExpirePendingFlows(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	st, err := c.Start(ctx, p.settings(), redirect, portalFlow())
	if err != nil {
		t.Fatal(err)
	}
	state, code := p.approve(t, st.AuthURL)
	changed := p.settings()
	changed.ClientID = "another"
	if _, _, err := c.Callback(ctx, changed, state, kept(st), code, ""); !errors.Is(err, ErrExpired) {
		t.Fatalf("callback after a settings change = %v, want ErrExpired", err)
	}
}

func TestStartRefusesUnsafeInputs(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	for name, tc := range map[string]struct {
		redirect string
		flow     Flow
	}{
		"http redirect":      {"http://ether.example.com/ether/api/auth/oidc/callback", portalFlow()},
		"redirect query":     {redirect + "?x=1", portalFlow()},
		"absolute return":    {redirect, Flow{Purpose: PurposePortal, Return: "https://evil.example.com/"}},
		"scheme-less return": {redirect, Flow{Purpose: PurposePortal, Return: "//evil.example.com/"}},
		"link without user":  {redirect, Flow{Purpose: PurposeLink, Return: "/ether/me"}},
		"sign-in with user":  {redirect, Flow{Purpose: PurposeOwner, ViewerID: 4, Return: "/ether/"}},
		"unknown purpose":    {redirect, Flow{Purpose: "admin", Return: "/ether/"}},
	} {
		if _, err := c.Start(ctx, p.settings(), tc.redirect, tc.flow); err == nil {
			t.Errorf("%s: Start accepted it", name)
		}
	}
	if _, err := c.Start(ctx, Settings{}, redirect, portalFlow()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured start = %v", err)
	}
}

func TestLinkFlowIsBoundToTheStartingViewer(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	st, handle, err := signIn(t, p, c, Flow{Purpose: PurposeLink, ViewerID: 7, Return: "/ether/me"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposeLink, 8); !errors.Is(err, ErrExpired) {
		t.Fatalf("take by another viewer = %v, want ErrExpired", err)
	}
	if _, _, err := c.Take(handle, st.Binding, p.settings(), PurposeLink, 7); err != nil {
		t.Fatal(err)
	}
}

func TestIssuerMustUseHTTPS(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://auth.example.com":          true,
		"https://auth.example.com/realms/x": true,
		"http://127.0.0.1:9000":             true,
		"http://auth.example.com":           false,
		"https://user@auth.example.com":     false,
		"https://auth.example.com/?a=b":     false,
		"auth.example.com":                  false,
	} {
		if got := ValidIssuer(raw); got != want {
			t.Errorf("ValidIssuer(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestEndSessionURL(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	got, err := c.EndSessionURL(context.Background(), p.settings(), "id-token", "https://ether.example.com/ether/?local=1")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	q := u.Query()
	if u.Path != "/logout" || q.Get("tenant") != "main" || q.Get("client_id") != "ether" ||
		q.Get("id_token_hint") != "id-token" || q.Get("post_logout_redirect_uri") != "https://ether.example.com/ether/?local=1" {
		t.Fatalf("end session URL = %s", got)
	}
}

func TestLogoutTokenValidation(t *testing.T) {
	p := newFakeProvider(t)
	c := New(p.srv.Client())
	ctx := context.Background()
	base := func() map[string]any {
		return map[string]any{
			"iss": p.issuer(), "aud": "ether", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
			"jti": "j1", "sub": "user-1", "sid": "session-1",
			"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
		}
	}
	got, err := c.VerifyLogoutToken(ctx, p.settings(), p.sign(base(), p.key))
	if err != nil || got.Subject != SubjectFor(p.issuer(), "user-1") || got.SessionID != "session-1" {
		t.Fatalf("valid logout token = %+v, %v", got, err)
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	for name, edit := range map[string]func(map[string]any) *rsa.PrivateKey{
		"no event":     func(c map[string]any) *rsa.PrivateKey { delete(c, "events"); return nil },
		"nonce":        func(c map[string]any) *rsa.PrivateKey { c["nonce"] = "n"; return nil },
		"no session":   func(c map[string]any) *rsa.PrivateKey { delete(c, "sub"); delete(c, "sid"); return nil },
		"audience":     func(c map[string]any) *rsa.PrivateKey { c["aud"] = "another"; return nil },
		"issuer":       func(c map[string]any) *rsa.PrivateKey { c["iss"] = "https://auth.example.com"; return nil },
		"wrong key":    func(c map[string]any) *rsa.PrivateKey { return other },
		"expired":      func(c map[string]any) *rsa.PrivateKey { c["exp"] = time.Now().Add(-time.Hour).Unix(); return nil },
		"not a logout": func(c map[string]any) *rsa.PrivateKey { c["events"] = map[string]any{"x": 1}; return nil },
	} {
		claims := base()
		key := edit(claims)
		if key == nil {
			key = p.key
		}
		if _, err := c.VerifyLogoutToken(ctx, p.settings(), p.sign(claims, key)); err == nil {
			t.Errorf("%s: logout token accepted", name)
		}
	}
	if _, err := c.VerifyLogoutToken(ctx, p.settings(), "not-a-jwt"); err == nil {
		t.Error("garbage logout token accepted")
	}
}

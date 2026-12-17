package admin_test

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/oidcsignin"
	"github.com/braedonsaunders/ether/internal/store"
)

const testIssuer = "https://auth.example.com"

// fakeOIDC stands in for the provider round trip: the real protocol checks
// live in internal/oidcsignin. It keeps the flow, binding and identity so the
// handler's cookie, redirect and account rules can be tested on their own.
type fakeOIDC struct {
	mu       sync.Mutex
	who      oidcsignin.Identity
	flow     oidcsignin.Flow
	redirect string
	hint     string
	back     string
}

const (
	fakeState   = "state-1"
	fakeHandle  = "handle-0123456789abcdef"
	fakeBinding = "binding-1"
)

func (f *fakeOIDC) Check(context.Context, oidcsignin.Settings) error { return nil }

func (f *fakeOIDC) Start(_ context.Context, _ oidcsignin.Settings, redirect string, fl oidcsignin.Flow) (oidcsignin.Started, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.flow, f.redirect = fl, redirect
	return oidcsignin.Started{AuthURL: testIssuer + "/authorize?state=" + fakeState, State: fakeState,
		Binding: fakeBinding, CookieKey: oidcsignin.CookieKey(fakeHandle)}, nil
}

func (f *fakeOIDC) Callback(_ context.Context, _ oidcsignin.Settings, state string, bindingFor func(string) string, _, providerError string) (oidcsignin.Flow, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if state != fakeState {
		return oidcsignin.Flow{}, "", oidcsignin.ErrExpired
	}
	if providerError != "" {
		return f.flow, "", oidcsignin.ErrCancelled
	}
	if bindingFor(oidcsignin.CookieKey(fakeHandle)) != fakeBinding {
		return f.flow, "", oidcsignin.ErrRejected
	}
	return f.flow, fakeHandle, nil
}

func (f *fakeOIDC) Take(handle, binding string, _ oidcsignin.Settings, purpose oidcsignin.Purpose, viewerID int64) (oidcsignin.Identity, oidcsignin.Flow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if handle != fakeHandle || binding != fakeBinding || purpose != f.flow.Purpose || viewerID != f.flow.ViewerID {
		return oidcsignin.Identity{}, oidcsignin.Flow{}, oidcsignin.ErrExpired
	}
	return f.who, f.flow, nil
}

func (f *fakeOIDC) EndSessionURL(_ context.Context, _ oidcsignin.Settings, hint, back string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hint, f.back = hint, back
	return testIssuer + "/logout", nil
}

func (f *fakeOIDC) VerifyLogoutToken(_ context.Context, _ oidcsignin.Settings, raw string) (oidcsignin.LogoutToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if raw != "signed-logout-token" {
		return oidcsignin.LogoutToken{}, oidcsignin.ErrRejected
	}
	return oidcsignin.LogoutToken{Subject: f.who.Subject}, nil
}

func (f *fakeOIDC) as(sub, email string, verified bool) {
	f.mu.Lock()
	f.who = oidcsignin.Identity{Subject: testIssuer + "|" + sub, Display: sub, Username: sub,
		Email: email, EmailVerified: verified, IDToken: "id-token-" + sub, SessionID: "sid-" + sub}
	f.mu.Unlock()
}

type oidcEnv struct {
	t       *testing.T
	h       http.Handler
	cfg     *config.Store
	oidc    *fakeOIDC
	local   *identity.Local
	ownerID int64
	cookie  *http.Cookie
}

func newOIDCEnv(t *testing.T, mutate func(*config.OIDC)) *oidcEnv {
	t.Helper()
	db := store.OpenTest(t)
	ctx := context.Background()
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, _ := identity.NewLocal(db)
	grants, _ := identity.NewGrants(db, users, time.Hour, nil)
	limiter, _ := identity.NewLoginLimiter(db, time.Minute, 100, 20, nil)
	cfg := newStore(t, func(c *config.Config) {
		c.OIDC = config.OIDC{Enabled: true, DisplayName: "Pocket ID", Issuer: testIssuer,
			ClientID: "ether", ClientSecret: "client-secret", AutoSignIn: true, ProviderLogout: true}
		if mutate != nil {
			mutate(&c.OIDC)
		}
	})
	fake := &fakeOIDC{}
	h := admin.NewHandler(admin.Deps{Config: cfg, LocalIdentity: local, IdentityGrants: grants,
		IdentityLimiter: limiter, RefreshViewers: users.RefreshViewers, OIDC: fake,
		UI: fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(`<!doctype html><html><head><title>Ether</title></head><body></body></html>`)}},
		LocalOwnerConfigured: func(ctx context.Context) bool {
			x, err := users.Owner(ctx)
			return err == nil && x.PlexID == 0
		}})
	if res := serve(h, req("POST", "/ether/api/setup/local", `{"username":"alice","password":"secret-pass1"}`)); res.Code != 200 {
		t.Fatalf("setup: %d %s", res.Code, res.Body)
	}
	if err = cfg.Update(func(c *config.Config) error { c.SetupComplete = true; return nil }); err != nil {
		t.Fatal(err)
	}
	owner, err := users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE auth_users SET email='alice@example.com' WHERE id=?`, owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO auth_users(id,plex_id,username,created_at,updated_at) VALUES(22,NULL,'viewer1',0,0)`); err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	return &oidcEnv{t: t, h: h, cfg: cfg, oidc: fake, local: local, ownerID: owner.ID}
}

// https builds a request from a browser that opened Ether over HTTPS.
func https(method, target, body string) *http.Request {
	r := req(method, target, body)
	r.Host = "ether.example.com"
	r.TLS = &tls.ConnectionState{}
	return r
}

// signIn runs start, the provider callback and finish, and returns the
// finish response.
func (e *oidcEnv) signIn(surface, open string) (callback string, finish map[string]any, code int) {
	e.t.Helper()
	res := serve(e.h, https("POST", "/ether/api/auth/oidc/start", `{"surface":"`+surface+`","open":"`+open+`"}`))
	if res.Code != 200 {
		e.t.Fatalf("start: %d %s", res.Code, res.Body)
	}
	e.cookie = nil
	for _, c := range res.Result().Cookies() {
		if strings.HasPrefix(c.Name, "__Host-ether_oidc_") {
			e.cookie = c
		}
	}
	if e.cookie == nil || !e.cookie.Secure || !e.cookie.HttpOnly || e.cookie.Path != "/" || e.cookie.SameSite != http.SameSiteLaxMode {
		e.t.Fatalf("binding cookie: %+v", e.cookie)
	}
	r := https("GET", "/ether/api/auth/oidc/callback?state="+fakeState+"&code=abc", "")
	r.AddCookie(e.cookie)
	res = serve(e.h, r)
	if res.Code != http.StatusSeeOther {
		e.t.Fatalf("callback: %d", res.Code)
	}
	callback = res.Header().Get("Location")
	r = https("POST", "/ether/api/auth/oidc/finish/"+surface, `{"handle":"`+fakeHandle+`"}`)
	r.AddCookie(e.cookie)
	res = serve(e.h, r)
	finish = map[string]any{}
	decode(e.t, res, &finish)
	return callback, finish, res.Code
}

func errorCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

func bearer(r *http.Request, token string) *http.Request {
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestOIDCPortalSignInOpensWebPlayer(t *testing.T) {
	e := newOIDCEnv(t, nil)
	if err := e.local.LinkOIDC(context.Background(), 22, testIssuer+"|viewer1", "viewer1"); err != nil {
		t.Fatal(err)
	}
	e.oidc.as("viewer1", "", false)
	callback, finish, code := e.signIn("viewer-portal", "vela")
	if callback != "/ether/me?open=vela#oidc="+fakeHandle {
		t.Fatalf("callback went to %q", callback)
	}
	if e.oidc.redirect != "https://ether.example.com/ether/api/auth/oidc/callback" {
		t.Fatalf("redirect URI %q", e.oidc.redirect)
	}
	token, _ := finish["token"].(string)
	if code != 200 || token == "" {
		t.Fatalf("finish: %d %v", code, finish)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)); res.Code != 200 {
		t.Fatalf("portal session rejected: %d", res.Code)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/config", ""), token)); res.Code != 401 {
		t.Fatalf("portal session reached the console: %d", res.Code)
	}
	// The handle is single use.
	r := https("POST", "/ether/api/auth/oidc/finish/viewer-portal", `{"handle":"`+fakeHandle+`"}`)
	if res := serve(e.h, r); res.Code == 200 {
		t.Fatal("handle redeemed twice without its cookie")
	}
	// A viewer is not the owner: the same account cannot open the console.
	if _, finish, code = e.signIn("owner", ""); code != 403 || errorCode(finish) != "not_owner" {
		t.Fatalf("viewer opened the console: %d %v", code, finish)
	}
}

func TestOIDCStartRefusesPlainHTTPAndUnknownReturns(t *testing.T) {
	e := newOIDCEnv(t, nil)
	if res := serve(e.h, req("POST", "/ether/api/auth/oidc/start", `{"surface":"owner"}`)); res.Code != 403 || !strings.Contains(res.Body.String(), "oidc_requires_https") {
		t.Fatalf("plain HTTP start: %d %s", res.Code, res.Body)
	}
	r := https("POST", "/ether/api/auth/oidc/start", `{"surface":"owner"}`)
	r.Header.Del("X-Ether-Request")
	if res := serve(e.h, r); res.Code != 403 {
		t.Fatalf("start without the CSRF header: %d", res.Code)
	}
	if res := serve(e.h, https("POST", "/ether/api/auth/oidc/start", `{"surface":"viewer-portal","open":"https://evil.example.com"}`)); res.Code != 200 {
		t.Fatalf("start: %d", res.Code)
	}
	if e.oidc.flow.Return != "/ether/me" {
		t.Fatalf("an unknown player changed the return path: %q", e.oidc.flow.Return)
	}
	// Bootstrap offers single sign-on only over HTTPS.
	var boot struct {
		OIDC *struct {
			Name string `json:"name"`
			Auto bool   `json:"auto"`
		} `json:"oidc"`
	}
	decode(t, serve(e.h, req("GET", "/ether/api/bootstrap", "")), &boot)
	if boot.OIDC != nil {
		t.Fatalf("bootstrap offered SSO over HTTP: %+v", boot.OIDC)
	}
	decode(t, serve(e.h, https("GET", "/ether/api/bootstrap", "")), &boot)
	if boot.OIDC == nil || boot.OIDC.Name != "Pocket ID" || !boot.OIDC.Auto {
		t.Fatalf("bootstrap: %+v", boot.OIDC)
	}
}

func TestOIDCCallbackFailuresFallBackToLocalSignIn(t *testing.T) {
	e := newOIDCEnv(t, nil)
	if res := serve(e.h, https("POST", "/ether/api/auth/oidc/start", `{"surface":"viewer-portal","open":"jellyfin"}`)); res.Code != 200 {
		t.Fatalf("start: %d", res.Code)
	}
	for name, tc := range map[string]struct{ query, want string }{
		"no binding cookie": {"state=" + fakeState + "&code=abc", "/ether/me?open=jellyfin&local=1#oidc_error=rejected"},
		"cancelled":         {"state=" + fakeState + "&error=access_denied", "/ether/me?open=jellyfin&local=1#oidc_error=cancelled"},
		"unknown state":     {"state=other&code=abc", "/ether/?local=1#oidc_error=expired"},
		"no state":          {"code=abc", "/ether/?local=1#oidc_error=expired"},
	} {
		res := serve(e.h, https("GET", "/ether/api/auth/oidc/callback?"+tc.query, ""))
		if got := res.Header().Get("Location"); res.Code != http.StatusSeeOther || got != tc.want {
			t.Errorf("%s: %d %q, want %q", name, res.Code, got, tc.want)
		}
	}
}

func TestOIDCOwnerNeedsExplicitLink(t *testing.T) {
	// Every automatic option is on and the provider vouches for the owner's
	// e-mail: the owner is still never linked or created automatically.
	e := newOIDCEnv(t, func(o *config.OIDC) { o.LinkVerifiedEmail, o.AutoProvision = true, true })
	e.oidc.as("alice-idp", "alice@example.com", true)
	if _, finish, code := e.signIn("owner", ""); code != 403 || errorCode(finish) != "not_linked" {
		t.Fatalf("unlinked account opened the console: %d %v", code, finish)
	}
	// The portal provisions a separate viewer instead of reaching the owner.
	_, finish, code := e.signIn("viewer-portal", "")
	token, _ := finish["token"].(string)
	if code != 200 || token == "" {
		t.Fatalf("provision: %d %v", code, finish)
	}
	var me struct {
		ID      int64 `json:"id"`
		IsOwner bool  `json:"isOwner"`
	}
	decode(t, serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)), &me)
	if me.ID == e.ownerID || me.IsOwner {
		t.Fatalf("provisioned the owner: %+v", me)
	}
	// That automatic link never opens the console.
	if _, finish, code := e.signIn("owner", ""); code != 403 {
		t.Fatalf("automatic link opened the console: %d %v", code, finish)
	}

	// After the owner links the account themselves, it signs in to the console.
	e.oidc.as("alice-own", "", false)
	if err := e.local.LinkOIDC(context.Background(), e.ownerID, testIssuer+"|alice-own", "alice"); err != nil {
		t.Fatal(err)
	}
	_, finish, code = e.signIn("owner", "")
	owner, _ := finish["token"].(string)
	if code != 200 || owner == "" {
		t.Fatalf("linked owner: %d %v", code, finish)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/config", ""), owner)); res.Code != 200 {
		t.Fatalf("owner session rejected: %d", res.Code)
	}
}

func TestOIDCAutoOptionsAreOptIn(t *testing.T) {
	e := newOIDCEnv(t, nil)
	e.oidc.as("stranger", "stranger@example.com", true)
	if _, finish, code := e.signIn("viewer-portal", ""); code != 403 || errorCode(finish) != "not_linked" {
		t.Fatalf("unknown account signed in with automatic options off: %d %v", code, finish)
	}

	e = newOIDCEnv(t, func(o *config.OIDC) { o.AutoProvision, o.RequiredGroup = true, "ether" })
	e.oidc.as("outsider", "", false)
	if _, finish, code := e.signIn("viewer-portal", ""); code != 403 {
		t.Fatalf("account outside the required group was created: %d %v", code, finish)
	}
	e.oidc.mu.Lock()
	e.oidc.who.Groups = []string{"ether"}
	e.oidc.mu.Unlock()
	if _, finish, code := e.signIn("viewer-portal", ""); code != 200 {
		t.Fatalf("group member: %d %v", code, finish)
	}
}

func TestOIDCSignOutAndBackchannelLogout(t *testing.T) {
	e := newOIDCEnv(t, nil)
	if err := e.local.LinkOIDC(context.Background(), 22, testIssuer+"|viewer1", "viewer1"); err != nil {
		t.Fatal(err)
	}
	e.oidc.as("viewer1", "", false)
	_, finish, _ := e.signIn("viewer-portal", "")
	token := finish["token"].(string)
	res := serve(e.h, bearer(https("POST", "/ether/api/auth/oidc/logout", `{"surface":"viewer-portal"}`), token))
	var out struct {
		URL string `json:"url"`
	}
	decode(t, res, &out)
	if res.Code != 200 || out.URL != testIssuer+"/logout" {
		t.Fatalf("logout: %d %s", res.Code, res.Body)
	}
	if e.oidc.hint != "id-token-viewer1" || e.oidc.back != "https://ether.example.com/ether/me?local=1" {
		t.Fatalf("provider logout hint %q back %q", e.oidc.hint, e.oidc.back)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)); res.Code != 401 {
		t.Fatalf("session survived sign-out: %d", res.Code)
	}

	// Back-channel logout ends the session signed in with that account and
	// nothing else.
	_, finish, _ = e.signIn("viewer-portal", "")
	ssoToken := finish["token"].(string)
	if err := e.local.UpsertPassword(context.Background(), 22, "viewer1", "viewer-pass1"); err != nil {
		t.Fatal(err)
	}
	login := serve(e.h, https("POST", "/ether/api/me/login", `{"username":"viewer1","password":"viewer-pass1"}`))
	var pw struct {
		Token string `json:"token"`
	}
	decode(t, login, &pw)
	if login.Code != 200 {
		t.Fatalf("password login: %d %s", login.Code, login.Body)
	}
	bad := https("POST", "/ether/api/auth/oidc/backchannel-logout", "logout_token=forged")
	bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := serve(e.h, bad); res.Code != 400 {
		t.Fatalf("forged logout token: %d", res.Code)
	}
	good := https("POST", "/ether/api/auth/oidc/backchannel-logout", url.Values{"logout_token": {"signed-logout-token"}}.Encode())
	good.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	good.Header.Del("X-Ether-Request")
	if res := serve(e.h, good); res.Code != 200 {
		t.Fatalf("back-channel logout: %d %s", res.Code, res.Body)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), ssoToken)); res.Code != 401 {
		t.Fatalf("single sign-on session survived back-channel logout: %d", res.Code)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), pw.Token)); res.Code != 200 {
		t.Fatalf("password session ended by back-channel logout: %d", res.Code)
	}
}

func TestOIDCAutoSignInMarksOnlyBrowserNavigations(t *testing.T) {
	const marker = `<meta name="ether-sso" content="auto">`
	nav := func(r *http.Request) *http.Request {
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("Sec-Fetch-Dest", "document")
		r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36")
		r.Header.Del("X-Ether-Request")
		return r
	}
	e := newOIDCEnv(t, nil)
	for name, tc := range map[string]struct {
		r    *http.Request
		want bool
	}{
		"browser":     {nav(https("GET", "/ether/", "")), true},
		"portal":      {nav(https("GET", "/ether/me", "")), true},
		"local":       {nav(https("GET", "/ether/me?local=1", "")), false},
		"plain HTTP":  {nav(req("GET", "/ether/", "")), false},
		"no metadata": {https("GET", "/ether/", ""), false},
		"app web view": {func() *http.Request {
			r := nav(https("GET", "/ether/me", ""))
			r.Header.Set("X-Requested-With", "org.jellyfin.mobile")
			return r
		}(), false},
		"android wv ua": {func() *http.Request {
			r := nav(https("GET", "/ether/me", ""))
			r.Header.Set("User-Agent", "Mozilla/5.0 (Linux; Android 14; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/140.0 Mobile Safari/537.36")
			return r
		}(), false},
	} {
		res := serve(e.h, tc.r)
		if got := strings.Contains(res.Body.String(), marker); res.Code != 200 || got != tc.want {
			t.Errorf("%s: %d marked=%v want %v", name, res.Code, got, tc.want)
		}
		if tc.want && res.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: marked page may be cached", name)
		}
	}
	// Automatic sign-in off: no marker even for a browser.
	e = newOIDCEnv(t, func(o *config.OIDC) { o.AutoSignIn = false })
	if res := serve(e.h, nav(https("GET", "/ether/", ""))); strings.Contains(res.Body.String(), marker) {
		t.Fatal("marked with automatic sign-in off")
	}
}

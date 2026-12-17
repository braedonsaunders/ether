package admin_test

import (
	"context"
	"crypto/tls"
	"errors"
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
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
	"github.com/braedonsaunders/ether/internal/store"
)

const testPlugin = "ether.oidc"

// fakeRedirectPlugin stands in for a sign-in plugin with the redirect
// routes. It answers start with a provider URL carrying Ether's state and
// complete with the account set by as, so the handler's flow, cookie,
// redirect and account rules can be tested on their own.
type fakeRedirectPlugin struct {
	mu       sync.Mutex
	who      signinwire.SignInIdentity
	start    signinwire.SignInStartRequest
	complete signinwire.SignInCompleteRequest
	enabled  bool
}

func (f *fakeRedirectPlugin) Providers(context.Context) []frontend.SignOnProvider {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.enabled {
		return nil
	}
	return []frontend.SignOnProvider{{ID: testPlugin, Name: "Pocket ID", Auto: true}}
}

func (f *fakeRedirectPlugin) Start(_ context.Context, _ string, req signinwire.SignInStartRequest) (signinwire.SignInStartResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start = req
	return signinwire.SignInStartResponse{RedirectURL: "https://auth.example.com/authorize?state=" + req.State, Data: "verifier"}, nil
}

func (f *fakeRedirectPlugin) Complete(_ context.Context, _ string, req signinwire.SignInCompleteRequest) (signinwire.SignInCompleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.complete = req
	if req.Data != "verifier" {
		return signinwire.SignInCompleteResponse{}, errors.New("lost the flow data")
	}
	if req.Query["error"] == "access_denied" {
		return signinwire.SignInCompleteResponse{Cancelled: true}, nil
	}
	return signinwire.SignInCompleteResponse{SignInIdentity: f.who, Username: f.who.DisplayName,
		SignOutURL: "https://auth.example.com/logout?back=" + url.QueryEscape(req.SignedOutURL)}, nil
}

func (f *fakeRedirectPlugin) Logout(_ context.Context, _ string, req signinwire.SignInLogoutRequest) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Body != "logout_token=signed" {
		return nil, errors.New("forged")
	}
	return []string{f.who.ExternalID}, nil
}

// The identity side of the plugin: the provider's view of the account.
func (f *fakeRedirectPlugin) SignInEnabled(context.Context, string) (bool, error) { return true, nil }

func (f *fakeRedirectPlugin) VerifySignIn(context.Context, string, string, string) (signinwire.SignInIdentity, error) {
	return signinwire.SignInIdentity{}, nil
}

func (f *fakeRedirectPlugin) LookupSignIn(_ context.Context, _ string, externalID string) (signinwire.SignInIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if externalID != f.who.ExternalID {
		return signinwire.SignInIdentity{}, nil
	}
	return f.who, nil
}

func (f *fakeRedirectPlugin) as(sub string, groups ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.who = signinwire.SignInIdentity{Active: true, ExternalID: "issuer|" + sub, DisplayName: sub}
	for _, g := range groups {
		f.who.Groups = append(f.who.Groups, signinwire.SignInGroup{ID: g, Name: g})
	}
}

type redirectEnv struct {
	t       *testing.T
	h       http.Handler
	plugin  *fakeRedirectPlugin
	local   *identity.Local
	ownerID int64
	cookie  *http.Cookie
}

func newRedirectEnv(t *testing.T, mutate func(*config.SignInProvider)) *redirectEnv {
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
	provider := config.SignInProvider{PluginID: testPlugin, Create: true, AutoSignIn: true,
		Groups: []config.SignInGroup{{Group: "ether", ViewerID: 22}}}
	if mutate != nil {
		mutate(&provider)
	}
	cfg := newStore(t, func(c *config.Config) { c.SignInProviders = []config.SignInProvider{provider} })
	fake := &fakeRedirectPlugin{enabled: true}
	identity.ConnectSignInProviders(local, grants, func() []config.SignInProvider { return cfg.Read().SignInProviders },
		func() identity.SignInBackend { return fake }, users.RefreshViewers)
	h := admin.NewHandler(admin.Deps{Config: cfg, LocalIdentity: local, IdentityGrants: grants,
		IdentityLimiter: limiter, RefreshViewers: users.RefreshViewers, RedirectSignIn: fake,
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
	// Provider access copies these policies; their packages own the tables.
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS safety_policies(user_id INTEGER PRIMARY KEY, policy TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS livetv_policies(user_id INTEGER PRIMARY KEY, data TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS catalog_viewer_rules(viewer_id INTEGER PRIMARY KEY, document TEXT NOT NULL, revision INTEGER NOT NULL)`,
	} {
		if _, err = db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	// Viewer 22 is the access template; viewer 23 has a local account.
	if _, err = db.Exec(`INSERT INTO auth_users(id,plex_id,username,created_at,updated_at) VALUES(22,NULL,'template',0,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO auth_users(id,plex_id,username,origin,created_at,updated_at) VALUES(23,NULL,'bob','local',0,0)`); err != nil {
		t.Fatal(err)
	}
	if err = users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	return &redirectEnv{t: t, h: h, plugin: fake, local: local, ownerID: owner.ID}
}

// https builds a request from a browser that opened Ether over HTTPS.
func https(method, target, body string) *http.Request {
	r := req(method, target, body)
	r.Host = "ether.example.com"
	r.TLS = &tls.ConnectionState{}
	return r
}

func bearer(r *http.Request, token string) *http.Request {
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func errorCode(body map[string]any) string {
	if e, ok := body["error"].(map[string]any); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

// begin posts to a start route and keeps the binding cookie. It returns the
// state Ether gave the plugin.
func (e *redirectEnv) begin(r *http.Request) string {
	e.t.Helper()
	res := serve(e.h, r)
	if res.Code != 200 {
		e.t.Fatalf("start: %d %s", res.Code, res.Body)
	}
	e.cookie = nil
	for _, c := range res.Result().Cookies() {
		if strings.HasPrefix(c.Name, "__Host-ether_signin_") {
			e.cookie = c
		}
	}
	if e.cookie == nil || !e.cookie.Secure || !e.cookie.HttpOnly || e.cookie.Path != "/" || e.cookie.SameSite != http.SameSiteLaxMode {
		e.t.Fatalf("binding cookie: %+v", e.cookie)
	}
	var out struct {
		URL string `json:"url"`
	}
	decode(e.t, res, &out)
	if !strings.HasPrefix(out.URL, "https://auth.example.com/authorize?state=") {
		e.t.Fatalf("provider URL %q", out.URL)
	}
	return e.plugin.start.State
}

// callback returns from the provider and gives the handle in the fragment.
func (e *redirectEnv) callback(state, extra string) (string, string) {
	e.t.Helper()
	r := https("GET", "/ether/api/auth/sign-in/"+testPlugin+"/callback?state="+state+extra, "")
	r.AddCookie(e.cookie)
	res := serve(e.h, r)
	if res.Code != http.StatusSeeOther {
		e.t.Fatalf("callback: %d", res.Code)
	}
	location := res.Header().Get("Location")
	_, handle, _ := strings.Cut(location, "#sso=")
	return location, handle
}

// signIn runs start, the provider callback and finish, and returns the
// finish response.
func (e *redirectEnv) signIn(surface, open string) (location string, finish map[string]any, code int) {
	e.t.Helper()
	state := e.begin(https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"`+surface+`","open":"`+open+`"}`))
	location, handle := e.callback(state, "&code=abc")
	r := https("POST", "/ether/api/auth/sign-in/finish", `{"handle":"`+handle+`","surface":"`+surface+`"}`)
	r.AddCookie(e.cookie)
	res := serve(e.h, r)
	finish = map[string]any{}
	decode(e.t, res, &finish)
	return location, finish, res.Code
}

func TestRedirectSignInCreatesViewerAndOpensWebPlayer(t *testing.T) {
	e := newRedirectEnv(t, nil)
	e.plugin.as("carol", "ether")
	location, finish, code := e.signIn("viewer-portal", "vela")
	if !strings.HasPrefix(location, "/ether/me?open=vela#sso=") {
		t.Fatalf("callback went to %q", location)
	}
	if e.plugin.start.CallbackURL != "https://ether.example.com/ether/api/auth/sign-in/ether.oidc/callback" {
		t.Fatalf("callback URL %q", e.plugin.start.CallbackURL)
	}
	if e.plugin.complete.Query["code"] != "abc" || e.plugin.complete.SignedOutURL != "https://ether.example.com/ether/me?local=1" {
		t.Fatalf("complete request: %+v", e.plugin.complete)
	}
	token, _ := finish["token"].(string)
	if code != 200 || token == "" {
		t.Fatalf("finish: %d %v", code, finish)
	}
	var me struct {
		ID      int64  `json:"id"`
		IsOwner bool   `json:"isOwner"`
		Name    string `json:"username"`
	}
	decode(t, serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)), &me)
	if me.ID == e.ownerID || me.ID == 22 || me.IsOwner || me.Name != "carol" {
		t.Fatalf("created viewer: %+v", me)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/config", ""), token)); res.Code != 401 {
		t.Fatalf("portal session reached the console: %d", res.Code)
	}
	// The handle is single use.
	_, handle, _ := strings.Cut(location, "#sso=")
	r := https("POST", "/ether/api/auth/sign-in/finish", `{"handle":"`+handle+`","surface":"viewer-portal"}`)
	r.AddCookie(e.cookie)
	if res := serve(e.h, r); res.Code == 200 {
		t.Fatal("handle redeemed twice")
	}
	// A viewer without a console role cannot open the console.
	if _, finish, code = e.signIn("owner", ""); code != 403 || errorCode(finish) != "not_owner" {
		t.Fatalf("viewer opened the console: %d %v", code, finish)
	}
}

func TestRedirectSignInFollowsGroupMapping(t *testing.T) {
	e := newRedirectEnv(t, func(p *config.SignInProvider) { p.Create = false })
	e.plugin.as("dave", "ether")
	if _, finish, code := e.signIn("viewer-portal", ""); code != 403 || errorCode(finish) != "not_linked" {
		t.Fatalf("created a viewer with createViewers off: %d %v", code, finish)
	}
	e = newRedirectEnv(t, nil)
	e.plugin.as("outsider", "other")
	if _, finish, code := e.signIn("viewer-portal", ""); code != 403 {
		t.Fatalf("account outside the mapped groups signed in: %d %v", code, finish)
	}
}

func TestRedirectSignInRefusesPlainHTTPAndUnknownReturns(t *testing.T) {
	e := newRedirectEnv(t, nil)
	e.plugin.as("carol", "ether")
	if res := serve(e.h, req("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"owner"}`)); res.Code != 503 {
		t.Fatalf("plain HTTP start: %d %s", res.Code, res.Body)
	}
	r := https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"owner"}`)
	r.Header.Del("X-Ether-Request")
	if res := serve(e.h, r); res.Code != 403 {
		t.Fatalf("start without the CSRF header: %d", res.Code)
	}
	if res := serve(e.h, https("POST", "/ether/api/auth/sign-in/other.plugin/start", `{"surface":"owner"}`)); res.Code != 503 {
		t.Fatalf("start with an unconfigured plugin: %d", res.Code)
	}
	state := e.begin(https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"viewer-portal","open":"https://evil.example.com"}`))
	if location, _ := e.callback(state, "&code=abc"); !strings.HasPrefix(location, "/ether/me#sso=") {
		t.Fatalf("an unknown player changed the return path: %q", location)
	}
	// Bootstrap offers redirect sign-in only over HTTPS.
	var boot struct {
		Providers []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Auto bool   `json:"auto"`
		} `json:"redirectSignIn"`
	}
	decode(t, serve(e.h, req("GET", "/ether/api/bootstrap", "")), &boot)
	if len(boot.Providers) != 0 {
		t.Fatalf("bootstrap offered redirect sign-in over HTTP: %+v", boot.Providers)
	}
	decode(t, serve(e.h, https("GET", "/ether/api/bootstrap", "")), &boot)
	if len(boot.Providers) != 1 || boot.Providers[0].ID != testPlugin || boot.Providers[0].Name != "Pocket ID" || !boot.Providers[0].Auto {
		t.Fatalf("bootstrap: %+v", boot.Providers)
	}
}

func TestRedirectSignInCallbackFailuresFallBackToLocalSignIn(t *testing.T) {
	e := newRedirectEnv(t, nil)
	e.plugin.as("carol", "ether")
	state := e.begin(https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"viewer-portal","open":"jellyfin"}`))
	if location, _ := e.callback(state, "&error=access_denied"); location != "/ether/me?open=jellyfin&local=1#sso_error=cancelled" {
		t.Errorf("cancelled: %q", location)
	}
	// A state is used once.
	if location, _ := e.callback(state, "&code=abc"); location != "/ether/?local=1#sso_error=expired" {
		t.Errorf("reused state: %q", location)
	}
	state = e.begin(https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/start", `{"surface":"viewer-portal","open":"jellyfin"}`))
	for name, tc := range map[string]struct{ query, want string }{
		"no binding cookie": {"state=" + state + "&code=abc", "/ether/?local=1#sso_error=rejected"},
		"unknown state":     {"state=other&code=abc", "/ether/?local=1#sso_error=expired"},
		"no state":          {"code=abc", "/ether/?local=1#sso_error=expired"},
	} {
		res := serve(e.h, https("GET", "/ether/api/auth/sign-in/"+testPlugin+"/callback?"+tc.query, ""))
		if got := res.Header().Get("Location"); res.Code != http.StatusSeeOther || got != tc.want {
			t.Errorf("%s: %d %q, want %q", name, res.Code, got, tc.want)
		}
	}
}

func TestRedirectSignInNeverReachesOwner(t *testing.T) {
	// The provider account is named like the owner: it still gets its own
	// viewer, or nothing, and never the console.
	e := newRedirectEnv(t, nil)
	e.plugin.as("alice", "ether")
	if _, finish, code := e.signIn("owner", ""); code == 200 {
		t.Fatalf("provider account opened the console: %v", finish)
	}
	if _, finish, code := e.signIn("viewer-portal", ""); code == 200 {
		var me struct {
			ID int64 `json:"id"`
		}
		decode(t, serve(e.h, bearer(https("GET", "/ether/api/me", ""), finish["token"].(string))), &me)
		if me.ID == e.ownerID {
			t.Fatal("provider account signed in as the owner")
		}
	}
}

func TestRedirectSignInLinkAndUnlink(t *testing.T) {
	e := newRedirectEnv(t, nil)
	if err := e.local.UpsertPassword(context.Background(), 23, "bob", "bob-password1"); err != nil {
		t.Fatal(err)
	}
	login := serve(e.h, https("POST", "/ether/api/me/login", `{"username":"bob","password":"bob-password1"}`))
	var pw struct {
		Token string `json:"token"`
	}
	decode(t, login, &pw)
	if login.Code != 200 {
		t.Fatalf("password login: %d %s", login.Code, login.Body)
	}
	e.plugin.as("bob-idp", "ether")
	state := e.begin(bearer(https("POST", "/ether/api/me/sign-in/"+testPlugin+"/link", `{}`), pw.Token))
	_, handle := e.callback(state, "&code=abc")
	r := bearer(https("POST", "/ether/api/me/sign-in/link/finish", `{"handle":"`+handle+`"}`), pw.Token)
	r.AddCookie(e.cookie)
	if res := serve(e.h, r); res.Code != 200 {
		t.Fatalf("link: %d %s", res.Code, res.Body)
	}
	_, finish, code := e.signIn("viewer-portal", "")
	var me struct {
		ID int64 `json:"id"`
	}
	decode(t, serve(e.h, bearer(https("GET", "/ether/api/me", ""), finish["token"].(string))), &me)
	if code != 200 || me.ID != 23 {
		t.Fatalf("linked account signed in as %d (%d)", me.ID, code)
	}
	// Linking hands access to the provider and ends the password sessions.
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), pw.Token)); res.Code != 401 {
		t.Fatalf("password session survived the link: %d", res.Code)
	}
	if res := serve(e.h, bearer(https("POST", "/ether/api/me/sign-in/unlink", `{}`), finish["token"].(string))); res.Code != 200 {
		t.Fatalf("unlink: %d %s", res.Code, res.Body)
	}
}

func TestRedirectSignOutAndProviderLogout(t *testing.T) {
	e := newRedirectEnv(t, nil)
	e.plugin.as("carol", "ether")
	_, finish, _ := e.signIn("viewer-portal", "")
	token := finish["token"].(string)
	res := serve(e.h, bearer(https("POST", "/ether/api/auth/sign-in/sign-out", `{"surface":"viewer-portal"}`), token))
	var out struct {
		URL string `json:"url"`
	}
	decode(t, res, &out)
	if res.Code != 200 || out.URL != "https://auth.example.com/logout?back="+url.QueryEscape("https://ether.example.com/ether/me?local=1") {
		t.Fatalf("sign-out: %d %s", res.Code, res.Body)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)); res.Code != 401 {
		t.Fatalf("session survived sign-out: %d", res.Code)
	}

	// Provider logout ends the sessions of that account.
	_, finish, _ = e.signIn("viewer-portal", "")
	token = finish["token"].(string)
	bad := https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/logout", "logout_token=forged")
	bad.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res := serve(e.h, bad); res.Code != 400 {
		t.Fatalf("forged logout: %d", res.Code)
	}
	good := https("POST", "/ether/api/auth/sign-in/"+testPlugin+"/logout", "logout_token=signed")
	good.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	good.Header.Del("X-Ether-Request")
	if res := serve(e.h, good); res.Code != 200 {
		t.Fatalf("provider logout: %d %s", res.Code, res.Body)
	}
	if res := serve(e.h, bearer(https("GET", "/ether/api/me", ""), token)); res.Code != 401 {
		t.Fatalf("session survived provider logout: %d", res.Code)
	}
}

func TestRedirectAutoSignInMarksOnlyBrowserNavigations(t *testing.T) {
	const marker = `<meta name="ether-sso" content="auto">`
	nav := func(r *http.Request) *http.Request {
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("Sec-Fetch-Dest", "document")
		r.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36")
		r.Header.Del("X-Ether-Request")
		return r
	}
	e := newRedirectEnv(t, nil)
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
	} {
		res := serve(e.h, tc.r)
		if got := strings.Contains(res.Body.String(), marker); res.Code != 200 || got != tc.want {
			t.Errorf("%s: %d marked=%v want %v", name, res.Code, got, tc.want)
		}
		if tc.want && res.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: marked page may be cached", name)
		}
	}
	// No provider signs in automatically: no marker even for a browser.
	e.plugin.mu.Lock()
	e.plugin.enabled = false
	e.plugin.mu.Unlock()
	if res := serve(e.h, nav(https("GET", "/ether/", ""))); strings.Contains(res.Body.String(), marker) {
		t.Fatal("marked without a redirect provider")
	}
}

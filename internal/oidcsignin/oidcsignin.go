// Package oidcsignin signs household members in through an OpenID Connect
// provider such as Pocket ID, Authelia, Authentik or Keycloak.
//
// It runs the authorization code flow with PKCE (S256), a state and a nonce,
// and verifies the returned ID token's signature against the provider's
// published keys, its issuer and its audience. It only proves who the
// provider says the person is: mapping that identity to a viewer and issuing
// Ether credentials stay with the identity and admin packages.
//
// A flow has three random values. The state travels through the provider
// and back to the callback. The binding stays in the starting browser (the
// caller keeps it in a host-only cookie), and both the callback and the
// redemption must present it, so a callback URL replayed in another browser
// is refused. The handle is handed to the starting page after the callback
// and is redeemed once.
package oidcsignin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/braedonsaunders/ether/internal/httpclient"
)

// FlowTTL bounds how long a person has to finish signing in at the provider
// and for the starting page to redeem the result.
const FlowTTL = 10 * time.Minute

// maxFlows caps pending flows so unauthenticated starts cannot grow memory
// without bound. Starts are also rate limited by the caller.
const maxFlows = 1024

// discoveryTTL is how long a provider's discovery document is reused.
// Signing keys refresh on their own when an unknown key ID appears.
const discoveryTTL = time.Hour

var (
	// ErrNotConfigured means OIDC sign-in is off or incomplete.
	ErrNotConfigured = errors.New("oidcsignin: not configured")
	// ErrExpired means the handle or state is unknown, used or expired, or
	// the provider settings changed while the flow was pending.
	ErrExpired = errors.New("oidcsignin: sign-in expired")
	// ErrBusy means too many sign-ins are pending.
	ErrBusy = errors.New("oidcsignin: too many pending sign-ins")
	// ErrRejected means the provider refused the sign-in or its answer did
	// not verify.
	ErrRejected = errors.New("oidcsignin: sign-in rejected")
	// ErrCancelled means the person cancelled at the provider, or the
	// provider could not sign them in without interaction.
	ErrCancelled = errors.New("oidcsignin: sign-in cancelled")
)

// Settings are the owner's provider settings. They are compared as a whole:
// a flow started under other settings is refused at its callback.
type Settings struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	// Scopes are requested in addition to openid, profile and email,
	// separated by spaces, for providers that send some claims (often
	// groups) only when asked.
	Scopes string
	// GroupsClaim names the claim that lists group membership ("groups"
	// when empty). Its value may be a list of strings or one string.
	GroupsClaim string
}

func (s Settings) normalized() Settings {
	return Settings{
		Issuer:       strings.TrimSpace(s.Issuer),
		ClientID:     strings.TrimSpace(s.ClientID),
		ClientSecret: strings.TrimSpace(s.ClientSecret),
		Scopes:       strings.Join(strings.Fields(s.Scopes), " "),
		GroupsClaim:  strings.TrimSpace(s.GroupsClaim),
	}
}

func (s Settings) groupsClaim() string {
	if s.GroupsClaim == "" {
		return "groups"
	}
	return s.GroupsClaim
}

// Usable reports whether s names a provider and a client.
func (s Settings) Usable() bool {
	s = s.normalized()
	return s.Issuer != "" && s.ClientID != ""
}

// Identity is the verified result of a sign-in.
type Identity struct {
	// Subject is unique per provider and person: the issuer and the
	// provider's sub claim. It never changes when the person renames
	// themselves at the provider.
	Subject string
	// Display is a readable name for sign-in method lists.
	Display string
	// Profile claims, from the ID token or the userinfo endpoint. They help
	// the caller match or create a viewer; they never identify the person.
	Email         string
	EmailVerified bool
	Username      string
	Name          string
	Groups        []string
	// SessionID is the provider's sid claim, when it sends one.
	SessionID string
	// IDToken is the raw ID token, kept only as the id_token_hint for
	// RP-initiated logout. It is never a credential for Ether.
	IDToken string
}

// SubjectFor joins an issuer and a sub claim into an identity subject.
func SubjectFor(issuer, sub string) string { return issuer + "|" + sub }

// Purpose says what a finished flow may be used for. A handle started for
// one purpose cannot be redeemed for another.
type Purpose string

const (
	// PurposeOwner signs in to the owner console.
	PurposeOwner Purpose = "owner"
	// PurposePortal signs in to the viewer portal.
	PurposePortal Purpose = "viewer-portal"
	// PurposeLink adds the provider account to the signed-in viewer.
	PurposeLink Purpose = "link"
)

// Flow describes a pending sign-in: what it is for and where the browser
// goes once the provider answers.
type Flow struct {
	Purpose Purpose
	// ViewerID binds a PurposeLink flow to the viewer who started it.
	ViewerID int64
	// Return is an Ether path (never another site) the callback sends the
	// browser back to. The caller builds and validates it.
	Return string
}

type flow struct {
	Flow
	settings    Settings
	redirectURL string
	verifier    string
	nonce       string
	state       string
	binding     string
	handle      string
	expires     time.Time
	done        bool
	identity    Identity
	err         error
}

type cachedProvider struct {
	p       *oidc.Provider
	endSess string
	fetched time.Time
}

// Client runs sign-in flows. The zero value is not usable; call New.
type Client struct {
	// HTTP is used for discovery, keys and the token exchange.
	HTTP *http.Client
	now  func() time.Time

	mu        sync.Mutex
	byState   map[string]*flow
	byHandle  map[string]*flow
	providers map[string]cachedProvider
}

// userAgent sets Ether's outbound User-Agent on provider requests.
type userAgent struct{ next http.RoundTripper }

func (u userAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", httpclient.UserAgent())
	return u.next.RoundTrip(r)
}

// New returns a Client that uses httpClient (a 15-second client that sends
// Ether's User-Agent when nil).
func New(httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second, Transport: userAgent{next: http.DefaultTransport}}
	}
	client := *httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		first := via[0]
		allowHTTP := first.URL.Scheme == "http" && via[len(via)-1].URL.Scheme == "http"
		if _, err := providerURL(req.URL.String(), allowHTTP); err != nil {
			return err
		}
		// A 307/308 can resend the token exchange body, including a
		// client secret. Keep credential-bearing redirects on the origin
		// that was advertised in discovery.
		if first.Method == http.MethodPost || first.Header.Get("Authorization") != "" {
			if req.URL.Scheme != first.URL.Scheme || !strings.EqualFold(req.URL.Host, first.URL.Host) {
				return errors.New("oidcsignin: cross-origin redirect for a credential request")
			}
		}
		if httpClient.CheckRedirect != nil {
			return httpClient.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("oidcsignin: stopped after 10 redirects")
		}
		return nil
	}
	return &Client{
		HTTP:      &client,
		now:       time.Now,
		byState:   map[string]*flow{},
		byHandle:  map[string]*flow{},
		providers: map[string]cachedProvider{},
	}
}

func (c *Client) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, c.HTTP)
}

// providerURL accepts HTTPS URLs, and plain HTTP only for a loopback host
// when allowHTTPLoopback is set (a provider on the same machine).
func providerURL(raw string, allowHTTPLoopback bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return nil, errors.New("oidcsignin: invalid provider URL")
	}
	host := u.Hostname()
	loopback := strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && allowHTTPLoopback && loopback) {
		return nil, errors.New("oidcsignin: provider URLs must use HTTPS")
	}
	return u, nil
}

// ValidIssuer reports whether raw is an issuer URL Ether accepts: HTTPS
// (plain HTTP only on loopback), with no credentials, query or fragment.
func ValidIssuer(raw string) bool {
	if strings.ContainsAny(raw, "?#|") {
		return false
	}
	_, err := providerURL(raw, true)
	return err == nil
}

// provider returns the discovered provider for issuer, reusing a recent one.
func (c *Client) provider(ctx context.Context, issuer string) (cachedProvider, error) {
	if !ValidIssuer(issuer) {
		return cachedProvider{}, errors.New("oidcsignin: invalid issuer URL")
	}
	issuerURL, _ := url.Parse(issuer)
	c.mu.Lock()
	cached, ok := c.providers[issuer]
	c.mu.Unlock()
	if ok && c.now().Sub(cached.fetched) < discoveryTTL {
		return cached, nil
	}
	// NewProvider refuses a discovery document whose issuer differs from
	// the configured one.
	p, err := oidc.NewProvider(c.ctx(ctx), issuer)
	if err != nil {
		return cachedProvider{}, fmt.Errorf("oidcsignin: discover %s: %w", issuer, err)
	}
	var metadata struct {
		JWKSURL    string   `json:"jwks_uri"`
		EndSession string   `json:"end_session_endpoint"`
		Challenges []string `json:"code_challenge_methods_supported"`
	}
	if err := p.Claims(&metadata); err != nil {
		return cachedProvider{}, fmt.Errorf("oidcsignin: read provider metadata: %w", err)
	}
	if len(metadata.Challenges) > 0 && !slices.Contains(metadata.Challenges, "S256") {
		return cachedProvider{}, errors.New("oidcsignin: provider does not support PKCE S256")
	}
	endpoint := p.Endpoint()
	endpoints := []string{endpoint.AuthURL, endpoint.TokenURL, metadata.JWKSURL}
	if userInfoURL := p.UserInfoEndpoint(); userInfoURL != "" {
		endpoints = append(endpoints, userInfoURL)
	}
	if metadata.EndSession != "" {
		endpoints = append(endpoints, metadata.EndSession)
	}
	for _, raw := range endpoints {
		if _, err := providerURL(raw, issuerURL.Scheme == "http"); err != nil {
			return cachedProvider{}, err
		}
	}
	cached = cachedProvider{p: p, endSess: metadata.EndSession, fetched: c.now()}
	c.mu.Lock()
	c.providers[issuer] = cached
	c.mu.Unlock()
	return cached, nil
}

// Check discovers the provider, which proves the issuer URL is right and
// reachable. It cannot prove the client ID or secret: only a real sign-in can.
func (c *Client) Check(ctx context.Context, s Settings) error {
	s = s.normalized()
	if !s.Usable() {
		return ErrNotConfigured
	}
	c.mu.Lock()
	delete(c.providers, s.Issuer)
	c.mu.Unlock()
	_, err := c.provider(ctx, s.Issuer)
	return err
}

func oauthConfig(p *oidc.Provider, s Settings, redirectURL string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     s.ClientID,
		ClientSecret: s.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  redirectURL,
		Scopes:       scopes(s),
	}
}

func scopes(s Settings) []string {
	out := []string{oidc.ScopeOpenID, "profile", "email"}
	for _, sc := range strings.Fields(s.Scopes) {
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out
}

// profileClaims are the claims Ether reads besides the subject.
// email_verified is a JSON boolean, though some providers send "true".
type profileClaims struct {
	PreferredUsername string          `json:"preferred_username"`
	Email             string          `json:"email"`
	EmailVerified     json.RawMessage `json:"email_verified"`
	Name              string          `json:"name"`
	SessionID         string          `json:"sid"`
	Groups            []string        `json:"-"`
}

// readClaims decodes the profile claims and the configured groups claim,
// which may hold a list of strings or a single string.
func readClaims(decode func(any) error, groupsClaim string) profileClaims {
	var c profileClaims
	_ = decode(&c)
	var all map[string]json.RawMessage
	if decode(&all) == nil {
		if raw, ok := all[groupsClaim]; ok {
			var list []string
			var one string
			if json.Unmarshal(raw, &list) == nil {
				c.Groups = list
			} else if json.Unmarshal(raw, &one) == nil && one != "" {
				c.Groups = []string{one}
			}
		}
	}
	return c
}

// merge fills claims missing from c with those from o.
func (c *profileClaims) merge(o profileClaims) {
	if c.PreferredUsername == "" {
		c.PreferredUsername = o.PreferredUsername
	}
	if c.Email == "" {
		c.Email, c.EmailVerified = o.Email, o.EmailVerified
	}
	if c.Name == "" {
		c.Name = o.Name
	}
	if len(c.Groups) == 0 {
		c.Groups = o.Groups
	}
}

func verifiedFlag(raw json.RawMessage) bool {
	v := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	return strings.EqualFold(v, "true")
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

func random() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// prune drops expired flows. c.mu must be held.
func (c *Client) prune(now time.Time) {
	for k, f := range c.byHandle {
		if !now.Before(f.expires) {
			delete(c.byHandle, k)
			delete(c.byState, f.state)
		}
	}
}

// Started is a new sign-in. AuthURL opens the provider. Binding goes to the
// starting browser in a cookie that the callback and the redemption carry
// back. CookieKey names that cookie: it is derived from the handle but
// cannot redeem it.
type Started struct {
	AuthURL, State, Binding, CookieKey string
}

// CookieKey is the part of a handle that names its binding cookie.
func CookieKey(handle string) string {
	if len(handle) > 16 {
		return handle[:16]
	}
	return handle
}

// Start begins a sign-in. redirectURL is this server's callback as the
// browser addresses it and must be registered with the provider.
func (c *Client) Start(ctx context.Context, s Settings, redirectURL string, f Flow) (Started, error) {
	s = s.normalized()
	if !s.Usable() {
		return Started{}, ErrNotConfigured
	}
	switch f.Purpose {
	case PurposeOwner, PurposePortal:
		if f.ViewerID != 0 {
			return Started{}, errors.New("oidcsignin: sign-in flows have no viewer")
		}
	case PurposeLink:
		if f.ViewerID <= 0 {
			return Started{}, errors.New("oidcsignin: link requires a viewer")
		}
	default:
		return Started{}, errors.New("oidcsignin: unknown purpose")
	}
	if !strings.HasPrefix(f.Return, "/") || strings.HasPrefix(f.Return, "//") || strings.ContainsAny(f.Return, "\\\r\n#") {
		return Started{}, errors.New("oidcsignin: invalid return path")
	}
	u, err := url.Parse(redirectURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Started{}, errors.New("oidcsignin: invalid redirect URL")
	}
	p, err := c.provider(ctx, s.Issuer)
	if err != nil {
		return Started{}, err
	}
	fl := &flow{
		Flow:        f,
		settings:    s,
		redirectURL: redirectURL,
		verifier:    oauth2.GenerateVerifier(),
		nonce:       random(),
		state:       random(),
		binding:     random(),
		handle:      random(),
		expires:     c.now().Add(FlowTTL),
	}
	c.mu.Lock()
	c.prune(c.now())
	if len(c.byHandle) >= maxFlows {
		c.mu.Unlock()
		return Started{}, ErrBusy
	}
	c.byState[fl.state] = fl
	c.byHandle[fl.handle] = fl
	c.mu.Unlock()
	authURL := oauthConfig(p.p, s, redirectURL).AuthCodeURL(fl.state,
		oauth2.S256ChallengeOption(fl.verifier),
		oidc.Nonce(fl.nonce),
	)
	return Started{AuthURL: authURL, State: fl.state, Binding: fl.binding, CookieKey: CookieKey(fl.handle)}, nil
}

// Callback finishes the flow named by state with the provider's answer.
// bindingFor returns the binding this browser kept under a cookie key; a
// callback from any other browser is refused. It returns the flow (so the caller knows where to
// send the browser) and the handle the starting page redeems. Every
// outcome, a provider error included, ends the state, so a state is used at
// most once. A failure is also kept under the handle so the page can learn
// why.
func (c *Client) Callback(ctx context.Context, current Settings, state string, bindingFor func(cookieKey string) string, code, providerError string) (Flow, string, error) {
	c.mu.Lock()
	f, ok := c.byState[state]
	if ok {
		delete(c.byState, state)
	}
	c.mu.Unlock()
	if !ok || !c.now().Before(f.expires) {
		return Flow{}, "", ErrExpired
	}
	binding := ""
	if bindingFor != nil {
		binding = bindingFor(CookieKey(f.handle))
	}
	if subtle.ConstantTimeCompare([]byte(binding), []byte(f.binding)) != 1 {
		// Not this browser's flow: say nothing about it, and leave the
		// handle for the browser that owns it to learn the outcome.
		c.mu.Lock()
		f.done, f.err = true, ErrRejected
		c.mu.Unlock()
		return Flow{}, "", fmt.Errorf("%w: callback from another browser", ErrRejected)
	}
	var identity Identity
	var err error
	if f.settings != current.normalized() {
		err = ErrExpired
	} else {
		identity, err = c.complete(ctx, f, code, providerError)
	}
	c.mu.Lock()
	f.done = true
	f.identity = identity
	f.err = err
	c.mu.Unlock()
	return f.Flow, f.handle, err
}

func (c *Client) complete(ctx context.Context, f *flow, code, providerError string) (Identity, error) {
	switch providerError {
	case "":
	case "access_denied", "login_required", "consent_required", "interaction_required", "account_selection_required":
		return Identity{}, ErrCancelled
	default:
		return Identity{}, ErrRejected
	}
	if code == "" {
		return Identity{}, ErrRejected
	}
	p, err := c.provider(ctx, f.settings.Issuer)
	if err != nil {
		return Identity{}, err
	}
	tok, err := oauthConfig(p.p, f.settings, f.redirectURL).Exchange(c.ctx(ctx), code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: token exchange failed", ErrRejected)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return Identity{}, fmt.Errorf("%w: no ID token", ErrRejected)
	}
	// Verify checks the signature against the provider's JWKS, the issuer,
	// the audience (our client ID) and expiry.
	idt, err := p.p.Verifier(&oidc.Config{ClientID: f.settings.ClientID, Now: c.now}).Verify(c.ctx(ctx), raw)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: ID token: %v", ErrRejected, err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(f.nonce)) != 1 {
		return Identity{}, fmt.Errorf("%w: nonce mismatch", ErrRejected)
	}
	if strings.TrimSpace(idt.Subject) == "" {
		return Identity{}, fmt.Errorf("%w: no subject", ErrRejected)
	}
	claims := readClaims(idt.Claims, f.settings.groupsClaim())
	// Some providers keep profile claims out of the ID token. Userinfo
	// answers count only for the same subject.
	if claims.Email == "" || claims.PreferredUsername == "" || len(claims.Groups) == 0 {
		if info, err := p.p.UserInfo(c.ctx(ctx), oauth2.StaticTokenSource(tok)); err == nil && info.Subject == idt.Subject {
			claims.merge(readClaims(info.Claims, f.settings.groupsClaim()))
		}
	}
	display := idt.Subject
	for _, v := range []string{claims.PreferredUsername, claims.Email, claims.Name} {
		if v = strings.TrimSpace(v); v != "" {
			display = v
			break
		}
	}
	groups := make([]string, 0, len(claims.Groups))
	for _, g := range claims.Groups {
		if g = clip(g, 256); g != "" && len(groups) < 256 {
			groups = append(groups, g)
		}
	}
	id := Identity{
		Subject:   SubjectFor(idt.Issuer, idt.Subject),
		Display:   clip(display, 128),
		Email:     clip(claims.Email, 320),
		Username:  clip(claims.PreferredUsername, 128),
		Name:      clip(claims.Name, 128),
		Groups:    groups,
		SessionID: clip(claims.SessionID, 256),
	}
	id.EmailVerified = id.Email != "" && verifiedFlag(claims.EmailVerified)
	if len(raw) <= 16<<10 {
		id.IDToken = raw
	}
	return id, nil
}

// Take returns the result of the flow named by handle once its callback has
// run, and releases it: a handle is redeemed at most once. The binding must
// match the starting browser's, and the purpose (and for links, the viewer)
// must match the flow's.
func (c *Client) Take(handle, binding string, current Settings, purpose Purpose, viewerID int64) (Identity, Flow, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.byHandle[handle]
	if !ok || f.Purpose != purpose || f.ViewerID != viewerID {
		return Identity{}, Flow{}, ErrExpired
	}
	if subtle.ConstantTimeCompare([]byte(binding), []byte(f.binding)) != 1 {
		return Identity{}, Flow{}, ErrRejected
	}
	if !f.done {
		return Identity{}, Flow{}, ErrExpired
	}
	delete(c.byHandle, handle)
	delete(c.byState, f.state)
	if !c.now().Before(f.expires) || f.settings != current.normalized() {
		return Identity{}, Flow{}, ErrExpired
	}
	if f.err != nil {
		return Identity{}, f.Flow, f.err
	}
	return f.identity, f.Flow, nil
}

// EndSessionURL builds the provider's RP-initiated logout URL. It returns ""
// when the provider publishes no end_session_endpoint. idTokenHint may be
// empty; client_id always identifies Ether.
func (c *Client) EndSessionURL(ctx context.Context, s Settings, idTokenHint, postLogoutRedirect string) (string, error) {
	s = s.normalized()
	if !s.Usable() {
		return "", ErrNotConfigured
	}
	p, err := c.provider(ctx, s.Issuer)
	if err != nil || p.endSess == "" {
		return "", err
	}
	u, err := url.Parse(p.endSess)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("client_id", s.ClientID)
	if idTokenHint != "" {
		q.Set("id_token_hint", idTokenHint)
	}
	if postLogoutRedirect != "" {
		q.Set("post_logout_redirect_uri", postLogoutRedirect)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// backchannelLogoutEvent is the event a logout token must carry.
const backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// LogoutToken is a verified back-channel logout request. Subject is joined
// with the issuer like Identity.Subject; either it or SessionID is set.
type LogoutToken struct {
	Subject   string
	SessionID string
}

// VerifyLogoutToken validates an OpenID Connect Back-Channel Logout token:
// signature (JWKS), issuer, audience, expiry, the logout event, no nonce,
// and a sub or sid claim.
func (c *Client) VerifyLogoutToken(ctx context.Context, s Settings, raw string) (LogoutToken, error) {
	s = s.normalized()
	if !s.Usable() {
		return LogoutToken{}, ErrNotConfigured
	}
	if raw == "" || len(raw) > 16<<10 {
		return LogoutToken{}, ErrRejected
	}
	p, err := c.provider(ctx, s.Issuer)
	if err != nil {
		return LogoutToken{}, err
	}
	tok, err := p.p.Verifier(&oidc.Config{ClientID: s.ClientID, Now: c.now}).Verify(c.ctx(ctx), raw)
	if err != nil {
		return LogoutToken{}, fmt.Errorf("%w: logout token: %v", ErrRejected, err)
	}
	var claims struct {
		Events map[string]json.RawMessage `json:"events"`
		Nonce  *string                    `json:"nonce"`
		SID    string                     `json:"sid"`
	}
	if err := tok.Claims(&claims); err != nil {
		return LogoutToken{}, fmt.Errorf("%w: logout token claims", ErrRejected)
	}
	if _, ok := claims.Events[backchannelLogoutEvent]; !ok || claims.Nonce != nil {
		return LogoutToken{}, fmt.Errorf("%w: not a logout token", ErrRejected)
	}
	out := LogoutToken{SessionID: clip(claims.SID, 256)}
	if sub := strings.TrimSpace(tok.Subject); sub != "" {
		out.Subject = SubjectFor(tok.Issuer, sub)
	}
	if out.Subject == "" && out.SessionID == "" {
		return LogoutToken{}, fmt.Errorf("%w: logout token names no session", ErrRejected)
	}
	return out, nil
}

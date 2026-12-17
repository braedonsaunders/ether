package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/browsernav"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plugins/signinwire"
	"github.com/braedonsaunders/ether/internal/signinflow"
)

// RedirectSignIn reaches the sign-in plugins that sign people in through a
// browser redirect (the sign_in_redirect capability). Ether keeps the
// flow, the session and the sign-in screens; the plugin talks to its
// provider.
type RedirectSignIn interface {
	// Providers lists the configured, enabled redirect providers in the
	// owner's order.
	Providers(ctx context.Context) []frontend.SignOnProvider
	Start(ctx context.Context, pluginID string, req signinwire.SignInStartRequest) (signinwire.SignInStartResponse, error)
	Complete(ctx context.Context, pluginID string, req signinwire.SignInCompleteRequest) (signinwire.SignInCompleteResponse, error)
	Logout(ctx context.Context, pluginID string, req signinwire.SignInLogoutRequest) ([]string, error)
}

// signInCallbackPath is the redirect URI to register with a provider, below
// each address people open Ether at.
func signInCallbackPath(pluginID string) string {
	return "/ether/api/auth/sign-in/" + url.PathEscape(pluginID) + "/callback"
}

// signInAutoMeta marks a page load that may start a redirect sign-in by
// itself. The server adds it only to top-level browser navigations (see
// browsernav.AutoSignIn) while a provider signs people in automatically.
const signInAutoMeta = `<meta name="ether-sso" content="auto">`

// webPlayers are the browser players the portal may open after signing in.
var webPlayers = []string{"jellyfin", "vela"}

// redirectProviders lists the redirect providers this request may use.
// Nothing is offered over plain HTTP, so a LAN address never loops through
// a provider that cannot send the browser back.
func (h *Handler) redirectProviders(r *http.Request) []frontend.SignOnProvider {
	if h.deps.RedirectSignIn == nil || h.deps.LocalIdentity == nil || h.deps.IdentityGrants == nil {
		return nil
	}
	if _, https := h.signInOrigin(r); !https {
		return nil
	}
	return h.deps.RedirectSignIn.Providers(r.Context())
}

func (h *Handler) redirectProvider(r *http.Request, id string) (frontend.SignOnProvider, bool) {
	for _, p := range h.redirectProviders(r) {
		if p.ID == id {
			return p, true
		}
	}
	return frontend.SignOnProvider{}, false
}

// signInOrigin is the address the browser used, which the provider must
// send it back to. Redirect sign-in needs HTTPS: the binding cookie is
// Secure and providers refuse plain-HTTP redirect URIs.
func (h *Handler) signInOrigin(r *http.Request) (clientnet.RequestOrigin, bool) {
	origin, ok := clientnet.Origin(r, h.proxyPrefixes()...)
	if !ok {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		origin = clientnet.RequestOrigin{Scheme: scheme, Host: r.Host}
	}
	return origin, origin.Scheme == "https" && origin.Host != ""
}

// signInBootstrap describes the redirect providers for the sign-in pages.
func (h *Handler) signInBootstrap(r *http.Request) []map[string]any {
	var out []map[string]any
	for _, p := range h.redirectProviders(r) {
		out = append(out, map[string]any{"id": p.ID, "name": p.Name, "auto": p.Auto})
	}
	return out
}

// signInAutoPage reports whether the page served for r may start a redirect
// sign-in without a click.
func (h *Handler) signInAutoPage(r *http.Request) bool {
	if !browsernav.AutoSignIn(r) {
		return false
	}
	return slices.ContainsFunc(h.redirectProviders(r), func(p frontend.SignOnProvider) bool { return p.Auto })
}

// withSignInAutoMeta adds the automatic sign-in marker to an HTML page.
func withSignInAutoMeta(page []byte) []byte {
	i := strings.Index(strings.ToLower(string(page)), "</head>")
	if i < 0 {
		return page
	}
	out := make([]byte, 0, len(page)+len(signInAutoMeta))
	out = append(out, page[:i]...)
	out = append(out, signInAutoMeta...)
	return append(out, page[i:]...)
}

// signInReturn is the Ether page the provider sends the browser back to:
// the console, or the viewer portal (optionally opening a web player). The
// server builds it from fixed parts, so a sign-in cannot be turned into a
// redirect to another site.
func signInReturn(origin clientnet.RequestOrigin, purpose signinflow.Purpose, open string) string {
	base := "/ether"
	if u, err := url.Parse(origin.BaseURL("/ether")); err == nil && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//") {
		base = u.Path
	}
	if purpose == signinflow.PurposeOwner {
		return base + "/"
	}
	out := base + "/me"
	if slices.Contains(webPlayers, open) {
		out += "?open=" + open
	}
	return out
}

// signInLocal adds the local-sign-in escape hatch to a return path, so a
// page that comes back from a failed sign-in shows the form instead of
// trying again.
func signInLocal(path string) string {
	if strings.Contains(path, "?") {
		return path + "&" + browsernav.LocalParam + "=1"
	}
	return path + "?" + browsernav.LocalParam + "=1"
}

// The binding cookie ties a flow to the browser that started it. The
// __Host- prefix keeps sibling domains from setting it, and SameSite=Lax
// lets the provider's top-level redirect carry it to the callback.
func signInBindingCookie(key string) string { return "__Host-ether_signin_" + key }

func setSignInBinding(w http.ResponseWriter, key, binding string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     signInBindingCookie(key),
		Value:    binding,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func signInBinding(r *http.Request, key string) string {
	if cookie, err := r.Cookie(signInBindingCookie(key)); err == nil {
		return cookie.Value
	}
	return ""
}

func (h *Handler) signInStart(w http.ResponseWriter, r *http.Request, f signinflow.Flow) {
	if _, ok := h.redirectProvider(r, f.PluginID); !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "this sign-in is not set up")
		return
	}
	origin, _ := h.signInOrigin(r)
	pending, err := h.signInFlows.Begin(f)
	switch {
	case errors.Is(err, signinflow.ErrBusy):
		writeError(w, http.StatusTooManyRequests, "rate_limit", "try again later")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	started, err := h.deps.RedirectSignIn.Start(r.Context(), f.PluginID, signinwire.SignInStartRequest{
		CallbackURL: origin.BaseURL(signInCallbackPath(f.PluginID)),
		State:       pending.State,
	})
	if err == nil {
		err = checkProviderURL(started.RedirectURL)
	}
	if err != nil {
		h.signInFlows.Cancel(pending.State)
		h.log.WarnContext(r.Context(), "sign-in: start", "plugin", f.PluginID, "err", err)
		writeError(w, http.StatusBadGateway, "sign_in_unavailable", "the sign-in provider could not be reached")
		return
	}
	h.signInFlows.Attach(pending.State, started.Data)
	setSignInBinding(w, pending.CookieKey, pending.Binding, int(signinflow.FlowTTL.Seconds()))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"url": started.RedirectURL})
}

// checkProviderURL accepts only an HTTPS address for the browser to open,
// so a plugin cannot point the page at a script or a plain-HTTP site.
func checkProviderURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("the provider address must be an HTTPS URL")
	}
	return nil
}

// handleSignInRedirectStart begins a same-tab sign-in to the console or the
// viewer portal. The page then navigates to the returned provider URL.
func (h *Handler) handleSignInRedirectStart(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	var body struct {
		Surface string `json:"surface"`
		Open    string `json:"open"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	purpose := signinflow.PurposePortal
	switch body.Surface {
	case "owner":
		purpose = signinflow.PurposeOwner
	case "viewer-portal":
	default:
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	origin, _ := h.signInOrigin(r)
	h.signInStart(w, r, signinflow.Flow{PluginID: r.PathValue("plugin"), Purpose: purpose, Return: signInReturn(origin, purpose, body.Open)})
}

// handleSignInLinkStart lets a signed-in viewer link their provider account.
func (h *Handler) handleSignInLinkStart(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	origin, _ := h.signInOrigin(r)
	h.signInStart(w, r, signinflow.Flow{PluginID: r.PathValue("plugin"), Purpose: signinflow.PurposeLink, ViewerID: u.ID,
		Return: signInReturn(origin, signinflow.PurposePortal, "")})
}

// handleSignInCallback receives the provider's redirect, has the plugin
// check it and sends the browser back to the page that started the sign-in.
// That page redeems the result with the handle in the fragment (which never
// reaches a server log) and its binding cookie. A failure goes back with
// the local sign-in form forced on, so a provider problem never loops.
func (h *Handler) handleSignInCallback(w http.ResponseWriter, r *http.Request) {
	pluginID := r.PathValue("plugin")
	q := r.URL.Query()
	var f signinflow.Flow
	data, handle := "", ""
	err := signinflow.ErrExpired
	if _, ok := h.redirectProvider(r, pluginID); ok && q.Get("state") != "" {
		f, data, handle, err = h.signInFlows.Claim(q.Get("state"), func(key string) string { return signInBinding(r, key) })
		if err == nil && f.PluginID != pluginID {
			err = signinflow.ErrRejected
			h.signInFlows.Finish(handle, signinflow.Result{}, err)
		}
	}
	origin, _ := h.signInOrigin(r)
	if err == nil {
		query := make(map[string]string, len(q))
		for k := range q {
			query[k] = q.Get(k)
		}
		var result signinflow.Result
		result, err = h.deps.RedirectSignIn.Complete(r.Context(), pluginID, signinwire.SignInCompleteRequest{
			CallbackURL:  origin.BaseURL(signInCallbackPath(pluginID)),
			Query:        query,
			Data:         data,
			SignedOutURL: origin.Scheme + "://" + origin.Host + signInLocal(signInReturn(origin, f.Purpose, "")),
		})
		switch {
		case err != nil:
		case result.Cancelled:
			err = signinflow.ErrCancelled
		case !result.Active:
			err = signinflow.ErrRejected
		case result.SignOutURL != "" && checkProviderURL(result.SignOutURL) != nil:
			result.SignOutURL = ""
		}
		h.signInFlows.Finish(handle, result, err)
	}
	target := f.Return
	if target == "" {
		target = signInReturn(origin, signinflow.PurposeOwner, "")
	}
	switch {
	case err == nil:
		target += "#sso=" + url.QueryEscape(handle)
	case errors.Is(err, signinflow.ErrCancelled):
		target = signInLocal(target) + "#sso_error=cancelled"
	case errors.Is(err, signinflow.ErrExpired):
		target = signInLocal(target) + "#sso_error=expired"
	default:
		h.log.WarnContext(r.Context(), "sign-in: callback", "plugin", pluginID, "err", err)
		target = signInLocal(target) + "#sso_error=rejected"
	}
	if err != nil && handle != "" {
		// The failure is already in the fragment. Drop the binding now.
		setSignInBinding(w, signinflow.CookieKey(handle), "", -1)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// signInTake redeems a finished flow for purpose. It writes the error itself
// and returns false when there is no usable account.
func (h *Handler) signInTake(w http.ResponseWriter, r *http.Request, handle string, purpose signinflow.Purpose, viewerID int64) (signinflow.Result, signinflow.Flow, bool) {
	if handle == "" || len(handle) > 128 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return signinflow.Result{}, signinflow.Flow{}, false
	}
	key := signinflow.CookieKey(handle)
	result, f, err := h.signInFlows.Take(handle, signInBinding(r, key), purpose, viewerID)
	setSignInBinding(w, key, "", -1)
	if err == nil {
		if _, ok := h.redirectProvider(r, f.PluginID); !ok {
			err = signinflow.ErrExpired
		}
	}
	switch {
	case errors.Is(err, signinflow.ErrCancelled):
		writeError(w, http.StatusUnauthorized, "cancelled", "The sign-in was cancelled.")
	case errors.Is(err, signinflow.ErrExpired):
		writeError(w, http.StatusNotFound, "expired", "This sign-in expired. Start again.")
	case err != nil:
		writeError(w, http.StatusUnauthorized, "rejected", "The sign-in was not completed.")
	default:
		return result, f, true
	}
	return signinflow.Result{}, signinflow.Flow{}, false
}

// handleSignInFinish issues a console or viewer portal session for the
// provider account that just signed in. The account goes through the
// provider's group mapping like a password sign-in, so the owner never
// signs in this way and the console opens only for an administrator role.
func (h *Handler) handleSignInFinish(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	var body struct {
		Handle  string `json:"handle"`
		Surface string `json:"surface"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	surface := body.Surface
	purpose := signinflow.Purpose(surface)
	if purpose != signinflow.PurposeOwner && purpose != signinflow.PurposePortal {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	result, f, ok := h.signInTake(w, r, body.Handle, purpose, 0)
	if !ok {
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	method := "plugin:" + f.PluginID
	viewerID, linkID, err := h.deps.LocalIdentity.SignInRedirect(r.Context(), f.PluginID, result.SignInIdentity, result.Username)
	if err != nil {
		h.emitLoginFailed(result.DisplayName, method, "not_linked", "Ether browser", "Web", ip.String())
		writeError(w, http.StatusForbidden, "not_linked", "That account has no access here. Ask the owner, or sign in another way.")
		return
	}
	token, refused := h.issueBrowserLogin(r, viewerID, &linkID, surface)
	if refused != "" {
		h.emitLoginFailed(result.DisplayName, method, refused, "Ether browser", "Web", ip.String())
		if refused == "not_owner" || purpose == signinflow.PurposeOwner {
			writeError(w, http.StatusForbidden, "not_owner", "That account can't open the console.")
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in rejected")
		return
	}
	h.signOutURLs.remember(token, result.SignOutURL)
	h.emitLoginSucceeded(viewerID, result.DisplayName, method, "Ether browser", "Web", ip.String())
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

// handleSignInLinkFinish links the provider account once the signed-in
// viewer who started the link has come back from the provider. From then
// on the provider's group mapping sets their access, as when the owner
// links a directory account.
func (h *Handler) handleSignInLinkFinish(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	var body struct {
		Handle string `json:"handle"`
	}
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	result, f, ok := h.signInTake(w, r, body.Handle, signinflow.PurposeLink, u.ID)
	if !ok {
		return
	}
	if err := h.deps.LocalIdentity.LinkDirectoryAccount(r.Context(), u.ID, f.PluginID, result.ExternalID); err != nil {
		writeError(w, http.StatusConflict, "identity_conflict", "That account can't be linked to you. Ask the owner.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSignInUnlink removes the signed-in viewer's provider link and
// restores the access they had before it.
func (h *Handler) handleSignInUnlink(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if err := h.deps.LocalIdentity.UnlinkDirectoryAccount(r.Context(), u.ID); err != nil {
		if errors.Is(err, identity.ErrDirectoryLinkConflict) || errors.Is(err, core.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "no such sign-in method")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not remove the sign-in method")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleSignInSignOut ends the presented browser session and returns where
// the page goes next: the provider's sign-out page when the plugin gave
// one, which returns to the local sign-in form, never into another
// automatic sign-in.
func (h *Handler) handleSignInSignOut(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	var body struct {
		Surface string `json:"surface"`
	}
	if decodeJSON(r, &body) != nil || (body.Surface != "owner" && body.Surface != "viewer-portal") {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	token := tokenFromRequest(r)
	next := ""
	if core.IsGrantCredential(token) && h.deps.IdentityGrants != nil {
		sum := sha256.Sum256([]byte(token))
		hash := hex.EncodeToString(sum[:])
		next = h.signOutURLs.take(hash)
		for _, surface := range []string{body.Surface, adminsSurface} {
			if surface == adminsSurface && body.Surface != "owner" {
				continue
			}
			if v, err := h.deps.IdentityGrants.Resolve(r.Context(), surface, token); err == nil {
				if surface == adminsSurface {
					_, err = h.deps.IdentityGrants.RevokeSurface(r.Context(), v.ID, surface, hash)
				} else {
					err = h.deps.IdentityGrants.RevokeGrant(r.Context(), v.ID, hash)
				}
				if err != nil {
					writeError(w, http.StatusServiceUnavailable, "session", "Could not sign out.")
					return
				}
				break
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"url": next})
}

// handleSignInProviderLogout forwards a provider's server-to-server sign-out
// notification (such as OpenID Connect Back-Channel Logout) to the plugin,
// which authenticates it, and ends the sessions of the accounts it names.
// It carries no Ether credentials or CSRF header.
func (h *Handler) handleSignInProviderLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pluginID := r.PathValue("plugin")
	if h.deps.RedirectSignIn == nil || h.deps.IdentityGrants == nil || !slices.ContainsFunc(h.deps.RedirectSignIn.Providers(r.Context()), func(p frontend.SignOnProvider) bool { return p.ID == pluginID }) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
		return
	}
	ids, err := h.deps.RedirectSignIn.Logout(r.Context(), pluginID, signinwire.SignInLogoutRequest{ContentType: r.Header.Get("Content-Type"), Body: string(body)})
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
		return
	}
	revoked, err := h.deps.IdentityGrants.RevokeProviderSessions(r.Context(), pluginID, ids)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not sign out")
		return
	}
	h.log.Info("sign-in: provider logout", "plugin", pluginID, "revoked", revoked)
	w.WriteHeader(http.StatusOK)
}

// signOutURLTTL bounds how long Ether remembers where a session signs out.
const signOutURLTTL = 7 * 24 * time.Hour

const maxSignOutURLs = 4096

type signOutURL struct {
	url     string
	expires time.Time
}

// signOutURLMemory keeps, in memory only, the provider sign-out page of
// browser sessions signed in through a redirect on this node. Losing it (a
// restart) only skips the provider's sign-out page.
type signOutURLMemory struct {
	mu sync.Mutex
	m  map[string]signOutURL
}

func (s *signOutURLMemory) remember(token, next string) {
	if next == "" {
		return
	}
	sum := sha256.Sum256([]byte(token))
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]signOutURL{}
	}
	for k, v := range s.m {
		if now.After(v.expires) {
			delete(s.m, k)
		}
	}
	if len(s.m) < maxSignOutURLs {
		s.m[hex.EncodeToString(sum[:])] = signOutURL{url: next, expires: now.Add(signOutURLTTL)}
	}
}

func (s *signOutURLMemory) take(hash string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[hash]
	delete(s.m, hash)
	if ok && time.Now().Before(v.expires) {
		return v.url
	}
	return ""
}

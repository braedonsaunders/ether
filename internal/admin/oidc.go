package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/browsernav"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/oidcsignin"
)

// OIDCSignIn runs single sign-on flows (satisfied by *oidcsignin.Client).
type OIDCSignIn interface {
	Check(ctx context.Context, s oidcsignin.Settings) error
	Start(ctx context.Context, s oidcsignin.Settings, redirectURL string, f oidcsignin.Flow) (oidcsignin.Started, error)
	Callback(ctx context.Context, current oidcsignin.Settings, state string, bindingFor func(string) string, code, providerError string) (oidcsignin.Flow, string, error)
	Take(handle, binding string, current oidcsignin.Settings, purpose oidcsignin.Purpose, viewerID int64) (oidcsignin.Identity, oidcsignin.Flow, error)
	EndSessionURL(ctx context.Context, s oidcsignin.Settings, idTokenHint, postLogoutRedirect string) (string, error)
	VerifyLogoutToken(ctx context.Context, s oidcsignin.Settings, raw string) (oidcsignin.LogoutToken, error)
}

// oidcCallbackPath is the redirect URI to register with the provider, below
// each address people open Ether at.
const oidcCallbackPath = "/ether/api/auth/oidc/callback"

// oidcAutoMeta marks a page load that may start single sign-on by itself.
// The server adds it only to top-level browser navigations (see
// browsernav.AutoSignIn) while automatic sign-in is on.
const oidcAutoMeta = `<meta name="ether-sso" content="auto">`

// webPlayers are the browser players the portal may open after signing in.
var webPlayers = []string{"jellyfin", "vela"}

func oidcSettings(c config.OIDC) oidcsignin.Settings {
	return oidcsignin.Settings{Issuer: c.Issuer, ClientID: c.ClientID, ClientSecret: c.ClientSecret,
		Scopes: c.Scopes, GroupsClaim: c.GroupsClaim}
}

// oidcConfig returns the settings when single sign-on is on, complete and
// backed by the identity services it needs.
func (h *Handler) oidcConfig() (config.OIDC, bool) {
	c := h.deps.Config.Read().OIDC
	return c, c.Usable() && h.deps.OIDC != nil && h.deps.LocalIdentity != nil && h.deps.IdentityGrants != nil
}

// oidcName is the provider name on sign-in buttons.
func oidcName(c config.OIDC) string {
	if name := strings.TrimSpace(c.DisplayName); name != "" {
		return name
	}
	return "SSO"
}

// oidcOrigin is the address the browser used, which the provider must send
// it back to. Single sign-on needs HTTPS: the binding cookie is Secure and
// providers refuse plain-HTTP redirect URIs.
func (h *Handler) oidcOrigin(r *http.Request) (clientnet.RequestOrigin, bool) {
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

// oidcBootstrap describes single sign-on for the sign-in pages. Nothing is
// offered over plain HTTP, so a LAN address never loops through a provider
// that cannot send the browser back.
func (h *Handler) oidcBootstrap(r *http.Request) map[string]any {
	c, ok := h.oidcConfig()
	if !ok {
		return nil
	}
	if _, https := h.oidcOrigin(r); !https {
		return nil
	}
	return map[string]any{"name": oidcName(c), "auto": c.AutoSignIn}
}

// oidcAutoPage reports whether the page served for r may start single
// sign-on without a click.
func (h *Handler) oidcAutoPage(r *http.Request) bool {
	c, ok := h.oidcConfig()
	if !ok || !c.AutoSignIn || !browsernav.AutoSignIn(r) {
		return false
	}
	_, https := h.oidcOrigin(r)
	return https
}

// withOIDCAutoMeta adds the automatic sign-in marker to an HTML page.
func withOIDCAutoMeta(page []byte) []byte {
	i := strings.Index(strings.ToLower(string(page)), "</head>")
	if i < 0 {
		return page
	}
	out := make([]byte, 0, len(page)+len(oidcAutoMeta))
	out = append(out, page[:i]...)
	out = append(out, oidcAutoMeta...)
	return append(out, page[i:]...)
}

// oidcReturn is the Ether page the provider sends the browser back to: the
// console, or the viewer portal (optionally opening a web player). The
// server builds it from fixed parts, so a sign-in cannot be turned into a
// redirect to another site.
func oidcReturn(origin clientnet.RequestOrigin, purpose oidcsignin.Purpose, open string) string {
	base := "/ether"
	if u, err := url.Parse(origin.BaseURL("/ether")); err == nil && strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//") {
		base = u.Path
	}
	if purpose == oidcsignin.PurposeOwner {
		return base + "/"
	}
	out := base + "/me"
	if slices.Contains(webPlayers, open) {
		out += "?open=" + open
	}
	return out
}

// oidcLocal adds the local-sign-in escape hatch to a return path, so a page
// that comes back from a failed sign-in shows the form instead of trying
// again.
func oidcLocal(path string) string {
	if strings.Contains(path, "?") {
		return path + "&" + browsernav.LocalParam + "=1"
	}
	return path + "?" + browsernav.LocalParam + "=1"
}

// The binding cookie ties a flow to the browser that started it. The
// __Host- prefix keeps sibling domains from setting it, and SameSite=Lax
// lets the provider's top-level redirect carry it to the callback.
func oidcBindingCookie(key string) string { return "__Host-ether_oidc_" + key }

func setOIDCBinding(w http.ResponseWriter, key, binding string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     oidcBindingCookie(key),
		Value:    binding,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func oidcBinding(r *http.Request, key string) string {
	if cookie, err := r.Cookie(oidcBindingCookie(key)); err == nil {
		return cookie.Value
	}
	return ""
}

func (h *Handler) oidcStart(w http.ResponseWriter, r *http.Request, f oidcsignin.Flow) {
	c, ok := h.oidcConfig()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "single sign-on is not set up")
		return
	}
	origin, https := h.oidcOrigin(r)
	if !https {
		writeError(w, http.StatusForbidden, "oidc_requires_https", "open Ether over HTTPS to use single sign-on")
		return
	}
	started, err := h.deps.OIDC.Start(r.Context(), oidcSettings(c), origin.BaseURL(oidcCallbackPath), f)
	switch {
	case errors.Is(err, oidcsignin.ErrBusy):
		writeError(w, http.StatusTooManyRequests, "rate_limit", "try again later")
		return
	case err != nil:
		h.log.WarnContext(r.Context(), "oidc: start sign-in", "err", err)
		writeError(w, http.StatusBadGateway, "oidc_unavailable", "the sign-in provider could not be reached")
		return
	}
	setOIDCBinding(w, started.CookieKey, started.Binding, int(oidcsignin.FlowTTL.Seconds()))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"url": started.AuthURL})
}

// handleOIDCStart begins a same-tab sign-in to the console or the viewer
// portal. The page then navigates to the returned provider URL.
func (h *Handler) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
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
	purpose := oidcsignin.PurposePortal
	switch body.Surface {
	case "owner":
		purpose = oidcsignin.PurposeOwner
	case "viewer-portal":
	default:
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	origin, _ := h.oidcOrigin(r)
	h.oidcStart(w, r, oidcsignin.Flow{Purpose: purpose, Return: oidcReturn(origin, purpose, body.Open)})
}

// handleOIDCLinkStart lets a signed-in viewer (the owner included) add their
// provider account as a sign-in method.
func (h *Handler) handleOIDCLinkStart(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	origin, _ := h.oidcOrigin(r)
	h.oidcStart(w, r, oidcsignin.Flow{Purpose: oidcsignin.PurposeLink, ViewerID: u.ID,
		Return: oidcReturn(origin, oidcsignin.PurposePortal, "")})
}

// handleOIDCCallback receives the provider's redirect, verifies it and sends
// the browser back to the page that started the sign-in. That page redeems
// the result with the handle in the fragment (which never reaches a server
// log) and its binding cookie. A failure goes back with the local sign-in
// form forced on, so a provider problem never loops.
func (h *Handler) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, ok := h.oidcConfig()
	var f oidcsignin.Flow
	handle := ""
	err := oidcsignin.ErrExpired
	if ok && q.Get("state") != "" {
		f, handle, err = h.deps.OIDC.Callback(r.Context(), oidcSettings(c), q.Get("state"),
			func(key string) string { return oidcBinding(r, key) }, q.Get("code"), q.Get("error"))
	}
	target := f.Return
	if target == "" {
		origin, _ := h.oidcOrigin(r)
		target = oidcReturn(origin, oidcsignin.PurposeOwner, "")
	}
	switch {
	case err == nil:
		target += "#oidc=" + url.QueryEscape(handle)
	case errors.Is(err, oidcsignin.ErrCancelled):
		target = oidcLocal(target) + "#oidc_error=cancelled"
	case errors.Is(err, oidcsignin.ErrExpired):
		target = oidcLocal(target) + "#oidc_error=expired"
	default:
		h.log.WarnContext(r.Context(), "oidc: sign-in callback", "err", err)
		target = oidcLocal(target) + "#oidc_error=rejected"
	}
	if err != nil && handle != "" {
		// Let the page redeem the handle to learn nothing more: the
		// failure is already in the fragment. Drop the binding now.
		setOIDCBinding(w, oidcsignin.CookieKey(handle), "", -1)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// oidcTake redeems a finished flow for purpose. It writes the error itself
// and returns false when there is no usable identity.
func (h *Handler) oidcTake(w http.ResponseWriter, r *http.Request, purpose oidcsignin.Purpose, viewerID int64) (oidcsignin.Identity, config.OIDC, bool) {
	var body struct {
		Handle string `json:"handle"`
	}
	if decodeJSON(r, &body) != nil || body.Handle == "" || len(body.Handle) > 128 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return oidcsignin.Identity{}, config.OIDC{}, false
	}
	c, ok := h.oidcConfig()
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "single sign-on is not set up")
		return oidcsignin.Identity{}, config.OIDC{}, false
	}
	key := oidcsignin.CookieKey(body.Handle)
	who, _, err := h.deps.OIDC.Take(body.Handle, oidcBinding(r, key), oidcSettings(c), purpose, viewerID)
	setOIDCBinding(w, key, "", -1)
	switch {
	case errors.Is(err, oidcsignin.ErrCancelled):
		writeError(w, http.StatusUnauthorized, "cancelled", "The sign-in was cancelled.")
	case errors.Is(err, oidcsignin.ErrExpired):
		writeError(w, http.StatusNotFound, "expired", "This sign-in expired. Start again.")
	case err != nil:
		writeError(w, http.StatusUnauthorized, "rejected", "The sign-in was not completed.")
	default:
		return who, c, true
	}
	return oidcsignin.Identity{}, config.OIDC{}, false
}

// handleOIDCFinish issues a console or viewer portal session for the
// provider account that just signed in.
func (h *Handler) handleOIDCFinish(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	surface := r.PathValue("surface")
	purpose := oidcsignin.Purpose(surface)
	if purpose != oidcsignin.PurposeOwner && purpose != oidcsignin.PurposePortal {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	who, c, ok := h.oidcTake(w, r, purpose, 0)
	if !ok {
		return
	}
	ip, _ := identity.ClientNet(r, h.proxyPrefixes()...)
	link, err := h.deps.LocalIdentity.OIDCViewer(r.Context(), who.Subject)
	if errors.Is(err, core.ErrUnauthorized) && purpose == oidcsignin.PurposePortal {
		link, err = h.oidcAutoViewer(r.Context(), c, who)
	}
	if err == nil && purpose == oidcsignin.PurposeOwner && link.Auto {
		// The console needs a link the person made while signed in.
		err = core.ErrUnauthorized
	}
	if err != nil {
		h.emitLoginFailed(who.Display, "oidc", "not_linked", "Ether browser", "Web", ip.String())
		writeError(w, http.StatusForbidden, "not_linked", "That account isn't linked to anyone here. Sign in another way and link it under Sign-in methods first.")
		return
	}
	token, refused := h.issueBrowserLogin(r, link.ViewerID, &link.IdentityID, surface)
	if refused != "" {
		h.emitLoginFailed(who.Display, "oidc", refused, "Ether browser", "Web", ip.String())
		if refused == "not_owner" || purpose == oidcsignin.PurposeOwner {
			writeError(w, http.StatusForbidden, "not_owner", "That account can't open the console.")
			return
		}
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in rejected")
		return
	}
	h.oidcSessions.remember(token, link.ViewerID, who)
	h.emitLoginSucceeded(link.ViewerID, who.Display, "oidc", "Ether browser", "Web", ip.String())
	writeJSON(w, http.StatusOK, map[string]any{"token": token})
}

// oidcAutoViewer applies the owner's automatic options to a provider account
// that is not linked yet: link it to the viewer with the same verified
// e-mail, or create a viewer. Neither ever reaches the owner, both need the
// required group when one is set, and both make links that cannot open the
// console.
func (h *Handler) oidcAutoViewer(ctx context.Context, c config.OIDC, who oidcsignin.Identity) (identity.OIDCLink, error) {
	if group := strings.TrimSpace(c.RequiredGroup); group != "" && !slices.Contains(who.Groups, group) {
		return identity.OIDCLink{}, identity.ErrNoMatch
	}
	issuer, _, _ := strings.Cut(who.Subject, "|")
	if c.LinkVerifiedEmail && who.EmailVerified && who.Email != "" {
		id, err := h.deps.LocalIdentity.AutoLinkOIDCEmail(ctx, issuer, who.Email, who.Subject, who.Display)
		if err == nil {
			h.log.Info("oidc: linked a first sign-in to an existing viewer by verified e-mail", "viewer", id)
			return h.deps.LocalIdentity.OIDCViewer(ctx, who.Subject)
		}
		if !errors.Is(err, identity.ErrNoMatch) {
			return identity.OIDCLink{}, err
		}
	}
	if !c.AutoProvision {
		return identity.OIDCLink{}, identity.ErrNoMatch
	}
	email := ""
	if who.EmailVerified {
		// An unverified address is not stored: a later e-mail match must
		// not trust it.
		email = who.Email
	}
	id, err := h.deps.LocalIdentity.ProvisionOIDCViewer(ctx, who.Subject, who.Display, who.Username, who.Name, email)
	if err != nil {
		return identity.OIDCLink{}, err
	}
	if h.deps.RefreshViewers != nil {
		if err = h.deps.RefreshViewers(ctx); err != nil {
			return identity.OIDCLink{}, err
		}
	}
	h.log.Info("oidc: created a viewer for a first sign-in", "viewer", id)
	return h.deps.LocalIdentity.OIDCViewer(ctx, who.Subject)
}

// handleOIDCLinkFinish links the provider account once the signed-in viewer
// who started the link has come back from the provider.
func (h *Handler) handleOIDCLinkFinish(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	who, _, ok := h.oidcTake(w, r, oidcsignin.PurposeLink, u.ID)
	if !ok {
		return
	}
	if err := h.deps.LocalIdentity.LinkOIDC(r.Context(), u.ID, who.Subject, who.Display); err != nil {
		if errors.Is(err, identity.ErrIdentityLinked) {
			writeError(w, http.StatusConflict, "identity_conflict", "That account already signs in as someone else.")
			return
		}
		writeError(w, http.StatusForbidden, "identity_conflict", "Unable to link that account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleOIDCUnlink removes one of the signed-in viewer's single sign-on
// links and ends the sessions it signed in.
func (h *Handler) handleOIDCUnlink(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil || h.deps.IdentityGrants == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if decodeJSON(r, &body) != nil || body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	err = h.deps.IdentityGrants.UnlinkOIDC(r.Context(), u.ID, body.ID)
	if errors.Is(err, core.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such sign-in method")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "could not remove the sign-in method")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleOIDCLogout ends the presented browser session and, when the owner
// turned on provider logout, returns the provider's end-session URL for the
// page to open. The provider then sends the browser back to the local
// sign-in form, never into another automatic sign-in.
func (h *Handler) handleOIDCLogout(w http.ResponseWriter, r *http.Request) {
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
	hint := ""
	if core.IsGrantCredential(token) && h.deps.IdentityGrants != nil {
		sum := sha256.Sum256([]byte(token))
		hash := hex.EncodeToString(sum[:])
		hint = h.oidcSessions.idToken(hash)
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
		h.oidcSessions.forget(hash)
	}
	out := map[string]string{"url": ""}
	if c, ok := h.oidcConfig(); ok && c.ProviderLogout {
		if origin, https := h.oidcOrigin(r); https {
			purpose := oidcsignin.PurposePortal
			if body.Surface == "owner" {
				purpose = oidcsignin.PurposeOwner
			}
			back := origin.Scheme + "://" + origin.Host + oidcLocal(oidcReturn(origin, purpose, ""))
			if u, err := h.deps.OIDC.EndSessionURL(r.Context(), oidcSettings(c), hint, back); err == nil {
				out["url"] = u
			} else {
				h.log.WarnContext(r.Context(), "oidc: provider logout", "err", err)
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleOIDCBackchannelLogout implements OpenID Connect Back-Channel
// Logout: the provider posts a signed logout token when a person signs out
// there, and Ether ends the browser sessions that account signed in. It is
// called server to server, so it carries no Ether credentials or CSRF
// header; the logout token's signature, issuer and audience authenticate it.
func (h *Handler) handleOIDCBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	c, ok := h.oidcConfig()
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
		return
	}
	tok, err := h.deps.OIDC.VerifyLogoutToken(r.Context(), oidcSettings(c), r.PostForm.Get("logout_token"))
	if err != nil {
		h.log.WarnContext(r.Context(), "oidc: back-channel logout refused", "err", err)
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid logout token")
		return
	}
	revoked := 0
	if tok.Subject != "" {
		n, err := h.deps.IdentityGrants.RevokeOIDCSessions(r.Context(), tok.Subject)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "could not sign out")
			return
		}
		revoked += n
	}
	for _, s := range h.oidcSessions.take(tok.Subject, tok.SessionID) {
		if err := h.deps.IdentityGrants.RevokeGrant(r.Context(), s.viewerID, s.hash); err == nil {
			revoked++
		}
	}
	h.log.Info("oidc: back-channel logout", "revoked", revoked)
	w.WriteHeader(http.StatusOK)
}

// handleTestOIDC checks that the issuer publishes a usable discovery
// document. The client ID and secret are only proven by a real sign-in.
func (h *Handler) handleTestOIDC(w http.ResponseWriter, r *http.Request) {
	prev := h.deps.Config.Get().OIDC
	cfg := redactOIDC(prev)
	if !decodeTestBody(w, r, &cfg) {
		return
	}
	var perrs placeholderErrors
	cfg = perrs.unredactOIDC(cfg, prev)
	if len(perrs) > 0 {
		writeSecretRequired(w, perrs)
		return
	}
	if !oidcsignin.ValidIssuer(strings.TrimSpace(cfg.Issuer)) {
		writeJSON(w, http.StatusOK, testResult{Error: "The issuer must be an HTTPS URL."})
		return
	}
	if h.deps.OIDC == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "single sign-on is unavailable")
		return
	}
	h.runTest(w, r, func(ctx context.Context) error { return h.deps.OIDC.Check(ctx, oidcSettings(cfg)) })
}

// oidcSessionTTL bounds how long Ether remembers a session's ID token (for
// the logout hint) and provider session ID (for back-channel logout by sid).
const oidcSessionTTL = 7 * 24 * time.Hour

const maxOIDCSessions = 4096

type oidcSession struct {
	hash, subject, sid, idToken string
	viewerID                    int64
	expires                     time.Time
}

// oidcSessionMemory keeps, in memory only, what logout needs for browser
// sessions signed in with single sign-on on this node. Losing it (a
// restart) only drops the logout hint; back-channel logout by subject does
// not depend on it.
type oidcSessionMemory struct {
	mu sync.Mutex
	m  map[string]oidcSession
}

func (s *oidcSessionMemory) remember(token string, viewerID int64, who oidcsignin.Identity) {
	sum := sha256.Sum256([]byte(token))
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]oidcSession{}
	}
	for k, v := range s.m {
		if now.After(v.expires) {
			delete(s.m, k)
		}
	}
	if len(s.m) >= maxOIDCSessions {
		return
	}
	hash := hex.EncodeToString(sum[:])
	s.m[hash] = oidcSession{hash: hash, subject: who.Subject, sid: who.SessionID, idToken: who.IDToken, viewerID: viewerID, expires: now.Add(oidcSessionTTL)}
}

func (s *oidcSessionMemory) idToken(hash string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[hash]; ok && time.Now().Before(v.expires) {
		return v.idToken
	}
	return ""
}

func (s *oidcSessionMemory) forget(hash string) {
	s.mu.Lock()
	delete(s.m, hash)
	s.mu.Unlock()
}

// take removes and returns the sessions with this provider session ID (or,
// when the logout names no session, every session of the subject).
func (s *oidcSessionMemory) take(subject, sid string) []oidcSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []oidcSession
	for k, v := range s.m {
		sameSubject := subject == "" || v.subject == subject
		if (sid != "" && v.sid == sid && sameSubject) || (sid == "" && subject != "" && v.subject == subject) {
			out = append(out, v)
			delete(s.m, k)
		}
	}
	return out
}

package admin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

// handleOwnerViewerPage lets the server owner open a viewer's viewer page
// (/ether/me) as that viewer. POST issues a viewer page session that ends
// after identity.OwnerViewTTL; DELETE ends it early. The session reaches the
// viewer page only, with exactly the viewer's own permissions.
func (h *Handler) handleOwnerViewerPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	access, ok := RequestAccess(r.Context())
	if !ok || !access.Owner || access.OwnerAPIScope != "" || !h.isOwner(r, tokenFromRequest(r)) ||
		h.deps.IdentityGrants == nil || h.deps.ActiveViewer == nil {
		writeError(w, 403, "forbidden", "owner required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, 400, "invalid", "invalid viewer")
		return
	}
	viewer, err := h.deps.ActiveViewer(r.Context(), id)
	if err != nil || viewer == nil {
		writeError(w, 404, "not_found", "viewer unavailable")
		return
	}
	if viewer.IsOwner || id == access.OwnerID {
		writeError(w, 400, "owner", "sign in to your own viewer page instead")
		return
	}
	name := strings.TrimSpace(viewer.Title)
	if name == "" {
		name = viewer.Username
	}
	if r.Method == http.MethodDelete {
		var body struct {
			Token string `json:"token"`
		}
		if decodeJSON(r, &body) != nil || body.Token == "" {
			writeError(w, 400, "invalid", "invalid request")
			return
		}
		err = h.deps.IdentityGrants.RevokeOwnerView(r.Context(), id, body.Token)
		if err != nil && !errors.Is(err, core.ErrUnauthorized) {
			writeError(w, 500, "unavailable", "unavailable")
			return
		}
		setAuditNote(r, name, nil)
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	token, err := h.deps.IdentityGrants.IssueOwnerView(r.Context(), id)
	if errors.Is(err, core.ErrUnauthorized) {
		writeError(w, 409, "unavailable", "this viewer can't sign in right now")
		return
	}
	if err != nil {
		writeError(w, 500, "unavailable", "unavailable")
		return
	}
	setAuditNote(r, name, nil)
	writeJSON(w, 200, map[string]any{
		"token": token, "name": name, "expiresIn": int(identity.OwnerViewTTL.Seconds()),
	})
}

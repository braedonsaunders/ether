package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/contactinfo"
)

// ViewerContacts stores each viewer's own contact details, which only the
// owner sees (satisfied by *contactinfo.Store).
type ViewerContacts interface {
	Get(ctx context.Context, viewerID int64) (contactinfo.Viewer, error)
	Set(ctx context.Context, viewerID int64, v contactinfo.Viewer) (contactinfo.Viewer, error)
}

// handleOwnerContact is GET /api/me/owner-contact: how viewers reach the
// owner. It is public, because the portal's sign-in screen shows it before
// anyone signs in, so it carries the server.contact fields and nothing else.
func (h *Handler) handleOwnerContact(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"contact": contactinfo.PublicOwner(h.deps.Config.Read().Server.Contact),
	})
}

// handleMeContactInfo is GET and PUT /api/me/contact-info: the signed-in
// viewer's own contact details.
func (h *Handler) handleMeContactInfo(w http.ResponseWriter, r *http.Request) {
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	h.viewerContactInfo(w, r, u.ID)
}

// handleViewerContactInfo is GET and PUT /api/viewers/{id}/contact-info:
// the owner's view of one viewer's contact details. Administrators do not
// see them; the portal tells viewers that only the owner does.
func (h *Handler) handleViewerContactInfo(w http.ResponseWriter, r *http.Request) {
	access, _ := RequestAccess(r.Context())
	if !access.Owner || access.Admins || h.deps.ActiveViewer == nil {
		writeError(w, http.StatusForbidden, "forbidden", "owner required")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid viewer")
		return
	}
	if viewer, err := h.deps.ActiveViewer(r.Context(), id); err != nil || viewer == nil {
		writeError(w, http.StatusNotFound, "not_found", "viewer unavailable")
		return
	}
	h.viewerContactInfo(w, r, id)
}

func (h *Handler) viewerContactInfo(w http.ResponseWriter, r *http.Request, viewerID int64) {
	if h.deps.ViewerContacts == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "contact info unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		v, err := h.deps.ViewerContacts.Get(r.Context(), viewerID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "contact_info", "contact info couldn't be read")
			return
		}
		writeJSON(w, http.StatusOK, v)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	var body contactinfo.Viewer
	if decodeJSON(r, &body) != nil {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	if problems := contactinfo.Validate(body); len(problems) > 0 {
		fields := make([]FieldError, 0, len(problems))
		for _, p := range problems {
			fields = append(fields, FieldError{Field: p.Field, Message: p.Message})
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{"code": "validation", "message": "contact info is invalid", "fields": fields},
		})
		return
	}
	saved, err := h.deps.ViewerContacts.Set(r.Context(), viewerID, body)
	if errors.Is(err, contactinfo.ErrInvalid) {
		writeError(w, http.StatusBadRequest, "validation", "contact info is invalid")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "contact_info", "contact info couldn't be saved")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

// SelfService backs "My settings" on /ether/me, where a viewer changes some
// of their own settings, and the owner's "Locked by owner" switches for
// them on the viewer's console page. The server applies a viewer's change
// only to a setting that is unlocked and allowed for them (a Kids account
// gets fewer settings); a locked one is refused.
type SelfService interface {
	// Settings is the signed-in viewer's own settings, locks and choices.
	Settings(ctx context.Context, viewerID int64) (any, error)
	// SaveSettings applies a partial change from the viewer.
	SaveSettings(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error)
	// SearchTitles finds movies and shows the viewer may see, to hide.
	SearchTitles(ctx context.Context, viewerID int64, query string) (any, error)
	// OwnerSettings is one viewer's locks, the adult libraries the
	// owner turned on for them and the viewer's own choices.
	OwnerSettings(ctx context.Context, viewerID int64) (any, error)
	// SaveOwnerSettings applies a partial change from the owner.
	SaveOwnerSettings(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error)
	// OwnerRestricted locks each of keys whose value now restricts the
	// viewer, after the owner set or changed it in the console.
	OwnerRestricted(ctx context.Context, viewerID int64, keys ...string) error
}

// SelfServiceInvalid is a change that breaks a rule; its text is shown to
// the viewer.
type SelfServiceInvalid string

func (e SelfServiceInvalid) Error() string { return string(e) }

// SelfServiceLocked is a change to a setting the owner locked, or one the
// viewer may not change at all; its text is shown to the viewer.
type SelfServiceLocked string

func (e SelfServiceLocked) Error() string { return string(e) }

const maxSelfServiceBody = 64 << 10

// handleMySettings is GET and PUT /api/me/settings.
func (h *Handler) handleMySettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if h.deps.SelfService == nil {
		writeError(w, http.StatusNotFound, "not_found", "My settings are not available.")
		return
	}
	if r.Method != http.MethodPut {
		v, err := h.deps.SelfService.Settings(r.Context(), viewer.ID)
		h.selfServiceReply(w, r, v, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSelfServiceBody)
	var fields map[string]json.RawMessage
	if decodeJSON(r, &fields) != nil || len(fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.SelfService.SaveSettings(r.Context(), viewer.ID, fields)
	h.selfServiceReply(w, r, v, err)
}

// handleMySettingsTitles is GET /api/me/settings/titles.
func (h *Handler) handleMySettingsTitles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if h.deps.SelfService == nil {
		writeError(w, http.StatusNotFound, "not_found", "My settings are not available.")
		return
	}
	v, err := h.deps.SelfService.SearchTitles(r.Context(), viewer.ID, r.URL.Query().Get("q"))
	h.selfServiceReply(w, r, v, err)
}

// handleViewerSelfServiceTitles is GET /api/viewers/{id}/self-service/titles.
func (h *Handler) handleViewerSelfServiceTitles(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	if h.deps.SelfService == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Viewer settings are not available.")
		return
	}
	v, err := h.deps.SelfService.SearchTitles(r.Context(), u.ID, r.URL.Query().Get("q"))
	h.selfServiceReply(w, r, v, err)
}

// handleViewerSelfService is GET and PUT /api/viewers/{id}/self-service.
func (h *Handler) handleViewerSelfService(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	if h.deps.SelfService == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Viewer settings are not available.")
		return
	}
	if r.Method != http.MethodPut {
		v, err := h.deps.SelfService.OwnerSettings(r.Context(), u.ID)
		h.selfServiceReply(w, r, v, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSelfServiceBody)
	var fields map[string]json.RawMessage
	if decodeJSON(r, &fields) != nil || len(fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	v, err := h.deps.SelfService.SaveOwnerSettings(r.Context(), u.ID, fields)
	if err == nil {
		keys := make([]string, 0, len(fields))
		for key := range fields {
			keys = append(keys, key)
		}
		setAuditNote(r, strconv.FormatInt(u.ID, 10), map[string]any{"changed": keys})
	}
	h.selfServiceReply(w, r, v, err)
}

func (h *Handler) selfServiceReply(w http.ResponseWriter, r *http.Request, v any, err error) {
	var invalid SelfServiceInvalid
	var locked SelfServiceLocked
	switch {
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrUnauthorized):
		writeError(w, http.StatusNotFound, "not_found", "No such viewer.")
	case errors.As(err, &locked):
		writeError(w, http.StatusForbidden, "locked", string(locked))
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, "invalid", string(invalid))
	case err != nil:
		h.log.WarnContext(r.Context(), "self-service settings", "err", err)
		writeError(w, http.StatusInternalServerError, "self_service", "That didn't work. Try again.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

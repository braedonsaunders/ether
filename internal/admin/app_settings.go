package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/braedonsaunders/ether/internal/appprefs"
)

// maxAppSettingsBody bounds one change to a viewer's app settings.
const maxAppSettingsBody = 16 << 10

// handleViewerAppSettings is GET and PUT /api/viewers/{id}/app-settings:
// the viewer's app settings (package appprefs) as Vela, Jellyfin and Emby
// use them. The owner changes them for the viewer; a PUT may carry any
// subset of the fields.
func (h *Handler) handleViewerAppSettings(w http.ResponseWriter, r *http.Request) {
	u, ok := h.viewerByID(w, r)
	if !ok {
		return
	}
	if h.deps.AppSettings == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "App settings are not available.")
		return
	}
	if r.Method != http.MethodPut {
		reply, err := h.deps.AppSettings.AppSettings(r.Context(), u.ID)
		h.appSettingsReply(w, r, reply, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAppSettingsBody)
	var change json.RawMessage
	if decodeJSON(r, &change) != nil || len(change) == 0 || change[0] != '{' {
		writeError(w, http.StatusBadRequest, "invalid", "invalid request")
		return
	}
	reply, err := h.deps.AppSettings.SaveAppSettings(r.Context(), u.ID, change)
	if err == nil {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(change, &fields)
		keys := make([]string, 0, len(fields))
		for key := range fields {
			keys = append(keys, key)
		}
		setAuditNote(r, strconv.FormatInt(u.ID, 10), map[string]any{"changed": keys})
	}
	h.appSettingsReply(w, r, reply, err)
}

func (h *Handler) appSettingsReply(w http.ResponseWriter, r *http.Request, reply appprefs.Reply, err error) {
	var invalid appprefs.Invalid
	switch {
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, "invalid", string(invalid))
	case err != nil:
		h.log.WarnContext(r.Context(), "app settings", "err", err)
		writeError(w, http.StatusInternalServerError, "app_settings", "That didn't work. Try again.")
	default:
		writeJSON(w, http.StatusOK, reply)
	}
}

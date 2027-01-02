package admin

import (
	"errors"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/safety"
)

// Device4K is one of a viewer's phones that Ether holds at 1080p by default.
type Device4K struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	App      string    `json:"app"`
	LastSeen time.Time `json:"lastSeen"`
	Allowed  bool      `json:"allowed"`
}

// Devices4K is the viewer's list. Locked means the owner turned the choice off.
// DownloadMaxHeight is the download limit when it is below 4K, otherwise 0.
type Devices4K struct {
	Locked            bool       `json:"locked"`
	DownloadMaxHeight int        `json:"downloadMaxHeight,omitempty"`
	Devices           []Device4K `json:"devices"`
}

// ErrUnknownDevice4K is a device the viewer has not played on.
var ErrUnknownDevice4K = errors.New("unknown device")

// handleMeDevices4K is GET and PUT /api/me/devices/4k: which of their own
// phones the signed-in viewer allows to play 4K.
func (h *Handler) handleMeDevices4K(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut && !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	u, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if h.deps.Devices4K == nil || h.deps.SetDevice4K == nil {
		writeError(w, http.StatusNotFound, "not_found", "unavailable")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodPut {
		var body struct {
			ID      string `json:"id"`
			Allowed bool   `json:"allowed"`
		}
		if err := decodeJSON(r, &body); err != nil || body.ID == "" {
			writeError(w, http.StatusBadRequest, "invalid", "invalid request")
			return
		}
		switch err := h.deps.SetDevice4K(r.Context(), u.ID, body.ID, body.Allowed); {
		case errors.Is(err, safety.ErrDevices4KOff):
			writeError(w, http.StatusForbidden, "locked", "The server owner turned this off.")
			return
		case errors.Is(err, ErrUnknownDevice4K):
			writeError(w, http.StatusNotFound, "not_found", "unknown device")
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, "unavailable", "unavailable")
			return
		}
	}
	list, err := h.deps.Devices4K(r.Context(), u.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "unavailable", "unavailable")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

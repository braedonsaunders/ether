package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasereports"
)

// ReleaseReporter backs "Report a problem" on /me: a viewer's recent plays
// and the reports they send about them. Reports only notify the owner.
type ReleaseReporter interface {
	// ReportablePlays lists the viewer's own recent plays with the version
	// each used and whether it is already reported.
	ReportablePlays(ctx context.Context, viewer *core.Viewer) (any, error)
	// ReportPlay reports the release one of the viewer's own plays used.
	// It returns core.ErrNotFound for a play that is not theirs, and the
	// releasereports errors for duplicates, limits and bad input.
	ReportPlay(ctx context.Context, viewer *core.Viewer, playID, reason, note string) (any, error)
}

// handleMeReports is GET and POST /api/me/reports.
func (h *Handler) handleMeReports(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	if h.deps.ReleaseReports == nil {
		writeError(w, http.StatusNotFound, "not_found", "Reports are unavailable.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		out, err := h.deps.ReleaseReports.ReportablePlays(r.Context(), viewer)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "reports", "Your recent plays couldn't be read.")
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return
	}
	var body struct {
		PlayID string `json:"playId"`
		Reason string `json:"reason"`
		Note   string `json:"note"`
	}
	if decodeJSON(r, &body) != nil || body.PlayID == "" || !releasereports.ValidReason(body.Reason) {
		writeError(w, http.StatusBadRequest, "invalid", "Choose a play and a reason.")
		return
	}
	out, err := h.deps.ReleaseReports.ReportPlay(r.Context(), viewer, body.PlayID, body.Reason, body.Note)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, out)
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "That play isn't in your history.")
	case errors.Is(err, releasereports.ErrDuplicate):
		writeError(w, http.StatusConflict, "already_reported", "You already reported this version.")
	case errors.Is(err, releasereports.ErrRateLimited):
		writeError(w, http.StatusTooManyRequests, "rate_limited", "You've sent a lot of reports today. Try again tomorrow.")
	case errors.Is(err, releasereports.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid", "This play can't be reported.")
	default:
		writeError(w, http.StatusInternalServerError, "reports", "Your report couldn't be sent.")
	}
}

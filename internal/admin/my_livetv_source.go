package admin

import (
	"context"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
)

// MyLiveTVSource backs "My Live TV source" on /ether/me: one IPTV playlist a
// viewer adds for themselves when the owner allows it. Its channels are
// theirs alone. Every method takes the signed-in viewer and checks again
// that they may have one (not a Kids account, Live TV on for them).
type MyLiveTVSource interface {
	// LiveTVSource reports whether the viewer may add a source, and the
	// source they have, if any.
	LiveTVSource(ctx context.Context, viewerID int64) (any, error)
	// SaveLiveTVSource adds or changes the viewer's source and loads it.
	SaveLiveTVSource(ctx context.Context, viewerID int64, in MyLiveTVSourceInput) (any, error)
	// RefreshLiveTVSource loads the viewer's source again now.
	RefreshLiveTVSource(ctx context.Context, viewerID int64) (any, error)
	// DeleteLiveTVSource removes the viewer's source and its channels.
	DeleteLiveTVSource(ctx context.Context, viewerID int64) (any, error)
}

// MyLiveTVSourceInput is the viewer's source form. An empty password keeps
// the saved one.
type MyLiveTVSourceInput struct {
	Name        string `json:"name"`
	PlaylistURL string `json:"playlistUrl"`
	GuideURL    string `json:"guideUrl,omitempty"`
	Username    string `json:"username,omitempty"`
	Password    string `json:"password,omitempty"`
}

// MyLiveTVSourceInvalid is a viewer request that breaks a rule; its text is
// shown to the viewer.
type MyLiveTVSourceInvalid string

func (e MyLiveTVSourceInvalid) Error() string { return string(e) }

const maxMyLiveTVSourceBody = 16 << 10

// myLiveTVSourceViewer is the signed-in viewer for a /api/me/livetv route,
// or false after answering.
func (h *Handler) myLiveTVSourceViewer(w http.ResponseWriter, r *http.Request) (*core.Viewer, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !csrfOK(r) {
		writeError(w, http.StatusForbidden, "csrf", "request rejected")
		return nil, false
	}
	viewer, err := h.portalViewer(r)
	if err != nil || viewer == nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return nil, false
	}
	if h.deps.MyLiveTVSource == nil {
		writeError(w, http.StatusNotFound, "not_found", "Live TV is off.")
		return nil, false
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxMyLiveTVSourceBody)
	}
	return viewer, true
}

// handleMyLiveTVSource is GET, PUT and DELETE /api/me/livetv/source.
func (h *Handler) handleMyLiveTVSource(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myLiveTVSourceViewer(w, r)
	if !ok {
		return
	}
	var v any
	var err error
	switch r.Method {
	case http.MethodPut:
		var in MyLiveTVSourceInput
		if decodeJSON(r, &in) != nil {
			writeError(w, http.StatusBadRequest, "invalid", "invalid request")
			return
		}
		v, err = h.deps.MyLiveTVSource.SaveLiveTVSource(r.Context(), viewer.ID, in)
	case http.MethodDelete:
		v, err = h.deps.MyLiveTVSource.DeleteLiveTVSource(r.Context(), viewer.ID)
	default:
		v, err = h.deps.MyLiveTVSource.LiveTVSource(r.Context(), viewer.ID)
	}
	h.myLiveTVSourceReply(w, r, v, err)
}

// handleMyLiveTVSourceRefresh is POST /api/me/livetv/source/refresh.
func (h *Handler) handleMyLiveTVSourceRefresh(w http.ResponseWriter, r *http.Request) {
	viewer, ok := h.myLiveTVSourceViewer(w, r)
	if !ok {
		return
	}
	v, err := h.deps.MyLiveTVSource.RefreshLiveTVSource(r.Context(), viewer.ID)
	h.myLiveTVSourceReply(w, r, v, err)
}

func (h *Handler) myLiveTVSourceReply(w http.ResponseWriter, r *http.Request, v any, err error) {
	var invalid MyLiveTVSourceInvalid
	switch {
	case errors.Is(err, core.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "You have no Live TV source.")
	case errors.As(err, &invalid):
		writeError(w, http.StatusBadRequest, "invalid", string(invalid))
	case errors.Is(err, core.ErrNotAvailable):
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Live TV is busy. Try again in a moment.")
	case err != nil:
		h.log.WarnContext(r.Context(), "my live tv source", "err", err)
		writeError(w, http.StatusInternalServerError, "my_livetv_source", "That didn't work. Try again.")
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

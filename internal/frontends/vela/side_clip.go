package vela

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rangefile"
)

// sideClipWait is how long one request waits for a clip still downloading;
// the download goes on and the client asks again.
const sideClipWait = 8 * time.Second

// sideClip is GET /vela/v0/side-clip/{id}: the viewer's side clip (a YouTube
// video id) from the server's clip cache. 202 while it downloads, 404 when the
// server cannot fetch clips, so the client falls back to YouTube's player.
func (i *instance) sideClip(w http.ResponseWriter, r *http.Request) {
	if _, _, err := i.viewer(r); err != nil {
		fail(w, err, r)
		return
	}
	if i.host.SideClips == nil {
		problem(w, http.StatusNotFound, "source", "side_clip_unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), sideClipWait)
	defer cancel()
	// ?height= caps the download (360, 480, 720 or 1080); none keeps the default ladder.
	height := 0
	if raw := r.URL.Query().Get("height"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			problem(w, http.StatusNotFound, "source", "side_clip_unavailable")
			return
		}
		height = parsed
	}
	file, mime, err := i.host.SideClips.OpenSideClip(ctx, r.PathValue("id"), height)
	switch {
	case errors.Is(err, frontend.ErrSideClipPreparing):
		w.Header().Set("Retry-After", "3")
		send(w, http.StatusAccepted, object{"state": "preparing", "retryAfterSeconds": 3})
		return
	case errors.Is(err, frontend.ErrNotAvailable):
		problem(w, http.StatusNotFound, "source", "side_clip_unavailable")
		return
	case err != nil:
		problem(w, http.StatusBadGateway, "source", "side_clip_failed")
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if err := rangefile.ServeFile(w, r, "side-clip.mp4", "side-clip:"+filepath.Base(file.Name()), time.Time{}, file); err != nil {
		http.NotFound(w, r)
	}
}

package silo

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// homeDismissal removes a card from the viewer's Continue Watching or Next Up
// row (PUT /api/v2/home/dismissals/{surface}/{id}). Both rows read the same
// per-viewer removal, keyed by the movie or by the episode's show, and resume
// state is kept, so playing the title again brings it back.
func (i *instance) homeDismissal(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	switch r.PathValue("surface") {
	case "continue_watching", "next_up":
	default:
		notFound(w)
		return
	}
	if i.host.Experience == nil {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	ctx := frontend.WithWatchOrigin(r.Context(), frontend.WatchOrigin{Surface: "silo", ClientID: device(r).ID})
	if err := i.host.Experience.RemoveFromContinue(ctx, v, key); err != nil {
		personalItemError(w, err)
		return
	}
	i.dropViewerSections(v.ID)
	w.WriteHeader(http.StatusNoContent)
}

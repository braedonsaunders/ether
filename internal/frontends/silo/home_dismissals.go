package silo

import (
	"net/http"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// homeDismissal removes a card from the viewer's Continue Watching or Next Up
// row (PUT /api/v2/home/dismissals/{surface}/{id}). Both rows read the same
// per-viewer removal, keyed by the movie or by the episode's show, and resume
// state is kept, so playing the title again brings it back. The body says what
// the card showed. A card overtaken by newer progress, on this or another
// device, removes nothing: the reply is still 204, and the app's next read of
// Home shows the newer card.
func (i *instance) homeDismissal(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		http.Error(w, "Unauthorized", 401)
		return
	}
	surface := r.PathValue("surface")
	if surface != "continue_watching" && surface != "next_up" {
		notFound(w)
		return
	}
	exp, ok := i.host.Experience.(frontend.ContinueDismisser)
	if !ok {
		http.Error(w, "Unavailable", 503)
		return
	}
	key, err := ids.ParseRatingKeyGUID(r.PathValue("id"))
	if err != nil {
		notFound(w)
		return
	}
	var body struct {
		ProgressUpdatedAt string `json:"progress_updated_at"`
		SeriesID          string `json:"series_id"`
	}
	if decode(r, &body) != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	var card frontend.ContinueCard
	if surface == "continue_watching" {
		at, err := time.Parse(time.RFC3339Nano, body.ProgressUpdatedAt)
		if err != nil {
			invalidDismissal(w, "progress_updated_at must be the card's time")
			return
		}
		card.ProgressAt = at
	} else if strings.TrimSpace(body.SeriesID) == "" {
		invalidDismissal(w, "series_id must be the card's series")
		return
	}
	ctx := frontend.WithWatchOrigin(r.Context(), frontend.WatchOrigin{Surface: "silo", ClientID: device(r).ID})
	if _, err := exp.DismissContinue(ctx, v, key, card); err != nil {
		personalItemError(w, err)
		return
	}
	i.dropViewerSections(v.ID)
	w.WriteHeader(http.StatusNoContent)
}

func invalidDismissal(w http.ResponseWriter, detail string) {
	problem(w, http.StatusUnprocessableEntity, siloProblemPrefix+"validation_failed", "Unprocessable Entity", detail)
}

package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// WritePartialHome writes this request’s latest encoded page when its budget
// expires, or an empty protocol container if the build had no page ready.
func WritePartialHome(w http.ResponseWriter, r *http.Request, body []byte) {
	format := model.XML
	if wantsJSON(r) {
		format = model.JSON
	}
	writePartialHomeFormat(w, r, body, format)
}

func writePartialHomeFormat(w http.ResponseWriter, r *http.Request, body []byte, format model.Format) {
	if len(body) == 0 {
		mc := &model.MediaContainer{}
		switch r.URL.Path {
		case "/hubs/search", "/hubs/search/voice":
			mc = emptyHubSearch()
		case "/search", "/library/search":
			mc = libraryContainer()
		case "/library/sections", "/library/sections/all":
			mc.Title1 = "Plex Library"
		}
		body, _ = model.Marshal(mc, format)
	}
	w.Header().Set("Content-Type", format.ContentType())
	w.Header().Add("Vary", "Accept")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func publishHomePartial(r *http.Request, body []byte) {
	// Middleware negotiates the fallback representation using the original
	// request. The completed partial uses the Plex request's resolved format.
	pr := FromContext(r.Context())
	if (pr.Format == model.JSON) == wantsJSON(r) {
		frontend.PublishHomePartial(r.Context(), body)
	}
}

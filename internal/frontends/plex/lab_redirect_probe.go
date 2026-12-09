package plex

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend/kit/labredirect"
	"github.com/go-chi/chi/v5"
)

func (s *Server) labPartRedirect(w http.ResponseWriter, r *http.Request) bool {
	return labredirect.Serve(w, r, s.log, "plex", r.URL.Path, chi.URLParam(r, "part"))
}

package admin

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/config"
)

func (h *Handler) handleOwnerContact(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"contact": config.PublicOwner(h.deps.Config.Read().Server.Contact),
	})
}

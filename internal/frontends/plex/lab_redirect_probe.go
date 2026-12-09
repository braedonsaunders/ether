package plex

// LAB-ONLY PROBE. Never merge. Lets the lab answer chosen Plex part reads with
// a single 307 to a capture URL, after normal authorisation, so we can measure
// which Plex apps resend X-Plex-Token to another host on a redirect.
// ETHER_LAB_PART_REDIRECT="<partID>=<url>,<partID>=<url>" (partID may be *), or
// ETHER_LAB_PART_REDIRECT_FILE naming a file with that text, re-read per request.

import (
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
)

func (s *Server) labPartRedirect(w http.ResponseWriter, r *http.Request) bool {
	spec := os.Getenv("ETHER_LAB_PART_REDIRECT")
	if f := os.Getenv("ETHER_LAB_PART_REDIRECT_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			spec = strings.TrimSpace(string(b))
		}
	}
	if spec == "" {
		return false
	}
	part := chi.URLParam(r, "part")
	for _, pair := range strings.Split(spec, ",") {
		id, target, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || (id != part && id != "*") || target == "" {
			continue
		}
		names := make([]string, 0, len(r.Header))
		for k := range r.Header {
			names = append(names, k)
		}
		sort.Strings(names)
		s.log.Info("LAB PROBE part redirect", "part", part, "path", r.URL.Path,
			"headerNames", strings.Join(names, ","), "plexTokenHeader", r.Header.Get("X-Plex-Token") != "",
			"plexTokenQuery", r.URL.Query().Get("X-Plex-Token") != "", "ua", r.UserAgent(), "target", target)
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return true
	}
	return false
}

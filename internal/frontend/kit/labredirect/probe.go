package labredirect

// LAB-ONLY PROBE. Never merge. Measures which clients retain account headers
// across a 307 after normal playback authorization.
// ETHER_LAB_PART_REDIRECT="<id>=<url>,<id>=<url>" (id may be *), or
// ETHER_LAB_PART_REDIRECT_FILE naming a file with that text, re-read per request.

import (
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
)

func Serve(w http.ResponseWriter, r *http.Request, log *slog.Logger, frontend, path, part string, aliases ...string) bool {
	if r.Method != http.MethodGet {
		return false
	}
	spec := os.Getenv("ETHER_LAB_PART_REDIRECT")
	if f := os.Getenv("ETHER_LAB_PART_REDIRECT_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			spec = strings.TrimSpace(string(b))
		}
	}
	if spec == "" {
		return false
	}
	for _, pair := range strings.Split(spec, ",") {
		id, target, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || (id != part && id != "*" && (id == "" || !slices.Contains(aliases, id))) || target == "" {
			continue
		}
		names := make([]string, 0, len(r.Header))
		for k := range r.Header {
			names = append(names, k)
		}
		slices.Sort(names)
		if log == nil {
			log = slog.Default()
		}
		log.Info("LAB PROBE part redirect", "frontend", frontend, "part", part, "path", path,
			"headerNames", strings.Join(names, ","), "plexTokenHeader", r.Header.Get("X-Plex-Token") != "",
			"plexTokenQuery", r.URL.Query().Get("X-Plex-Token") != "", "ua", r.UserAgent(), "target", target)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
		return true
	}
	return false
}

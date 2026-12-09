package sessions

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontend/kit/labredirect"
)

// All three MediaBrowser wire routes converge at the same authorized file
// read. Keep the original wire route for matching, with grants removed for logs.
func (b *Broker) labPartRedirect(w http.ResponseWriter, r *http.Request, s *brokerSession) bool {
	if (s.public.Protocol != "jellyfin" && s.public.Protocol != "emby") ||
		r.Method != http.MethodGet || s.format != frontend.StreamDirect || s.live || s.public.Purpose == "preview" ||
		core.DownloadRange(r.Context()) || directHopPrefix(r, s) == "" {
		return false
	}
	query := r.URL.Query()
	for key := range query {
		if strings.EqualFold(key, "download") {
			return false
		}
	}
	path, ok := wirePath(r)
	if !ok {
		return false
	}
	parts := strings.Split(path, "/")
	for i := 0; i+3 < len(parts); i++ {
		if strings.EqualFold(parts[i], "sessions") {
			switch strings.ToLower(parts[i+1]) {
			case "media":
				parts[i+3] = "[grant]"
			case "lazy":
				parts[i+2] = "[grant]"
			}
		}
	}
	aliases := []string{ids.Decimal(int64(s.public.Item)), r.PathValue("id"), s.versionHandle, s.detailSource}
	for key, values := range query {
		if strings.EqualFold(key, "MediaSourceId") {
			aliases = append(aliases, values...)
		}
	}
	return labredirect.Serve(w, r, b.deps.Logger, string(s.public.Protocol), strings.Join(parts, "/"),
		ids.RatingKeyGUID(s.public.Item), aliases...)
}

package mediabrowser

import (
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
)

// lazySourceURL issues a scoped path relative to the server base. The broker
// opens a release only when the client fetches the capability.
func (i *instance) lazySourceURL(r *http.Request, credential string, plan frontend.PlanRequest) string {
	if i.host.LazyStreams == nil || credential == "" {
		return ""
	}
	path, err := i.host.LazyStreams.Issue(i.identityContext(r), credential, plan)
	if err != nil || !strings.HasPrefix(path, "/sessions/lazy/") || strings.ContainsAny(path, "?#\\\r\n") {
		return ""
	}
	parts := strings.Split(path, "/")
	if len(parts) != 5 || parts[3] == "" || parts[4] != "file" || parts[3] == "." || parts[3] == ".." {
		return ""
	}
	for _, c := range parts[3] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return path
}

func (i *instance) lazyMedia(w http.ResponseWriter, r *http.Request) {
	mediasafety.SetHeaders(w)
	if i.host.LazyStreams == nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	i.host.LazyStreams.ServeHTTP(w, r)
}

// validScopedMediaPath restricts a direct-play Path to an Ether session grant.
func validScopedMediaPath(path string) bool {
	if !strings.HasPrefix(path, "/sessions/media/") || strings.ContainsAny(path, "?#%\\\r\n") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// The wire container names differ from the broker's HLS segment names.
// Never substitute the source container or infer an output from a URL.
func hlsContainerDTO(plan frontend.PlayPlan) string {
	if !plan.HLS {
		return ""
	}
	switch plan.HLSContainer {
	case "mpegts":
		return "ts"
	case "fmp4":
		return "mp4"
	case "mkv":
		return "mkv"
	default:
		return ""
	}
}

package mediabrowser

import (
	"bytes"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

var playlistURIAttribute = regexp.MustCompile(`([:,]URI=")([^"]*)"`)

// Infuse can resolve playlist references against the original video URL even
// after a redirect. Anchor them to the public broker path, retaining the same
// grant and rendition without relying on the player's choice of base URL.
func (i *instance) serveSessionMedia(w http.ResponseWriter, r *http.Request) {
	if i.protocol == "emby" {
		i.embyMediaHeaders(w, r)
	}
	parts := strings.SplitN(r.URL.Path, "/", 6)
	if len(parts) != 6 || !strings.HasSuffix(parts[5], ".m3u8") {
		i.host.Sessions.ServeMedia(w, r)
		return
	}
	playlist := &sessionPlaylistResponse{ResponseWriter: w, status: http.StatusOK}
	i.host.Sessions.ServeMedia(playlist, r)
	if playlist.status == http.StatusOK {
		if r.Method == http.MethodHead && strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "mpegurl") {
			// The original length doesn't describe the rewritten GET body.
			w.Header().Del("Content-Length")
		} else if bytes.HasPrefix(playlist.body.Bytes(), []byte("#EXTM3U")) {
			prefix := requestRedirectPrefix(r, i.host.Origin)
			base := url.URL{Path: clientnet.RedirectPath(prefix, "", r.URL.Path)}
			scope := clientnet.RedirectPath(prefix, "", strings.Join(parts[:5], "/")+"/")
			body := rootSessionPlaylist(playlist.body.String(), &base, scope)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(playlist.status)
			_, _ = w.Write([]byte(body))
			return
		}
	}
	w.WriteHeader(playlist.status)
	_, _ = playlist.body.WriteTo(w)
}

func rootSessionPlaylist(body string, base *url.URL, scope string) string {
	resolve := func(raw string) string {
		ref, err := url.Parse(raw)
		if err != nil || ref.IsAbs() || ref.Host != "" || strings.HasPrefix(raw, "/") || ref.Path == "" {
			return raw
		}
		target := base.ResolveReference(ref)
		if !strings.HasPrefix(target.Path, scope) {
			return raw
		}
		return target.String()
	}
	lines := strings.Split(body, "\n")
	for n, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-"):
			lines[n] = playlistURIAttribute.ReplaceAllStringFunc(line, func(attr string) string {
				start := len(`:URI="`)
				return attr[:start] + resolve(attr[start:len(attr)-1]) + `"`
			})
		case trimmed != "" && !strings.HasPrefix(trimmed, "#"):
			lines[n] = strings.Replace(line, trimmed, resolve(trimmed), 1)
		}
	}
	return strings.Join(lines, "\n")
}

type sessionPlaylistResponse struct {
	http.ResponseWriter
	body        bytes.Buffer
	status      int
	wroteHeader bool
}

func (w *sessionPlaylistResponse) WriteHeader(status int) {
	if status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
}

func (w *sessionPlaylistResponse) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}

func (w *sessionPlaylistResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

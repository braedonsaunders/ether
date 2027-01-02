package livetv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// FFmpeg also accepts unquoted attributes despite the HLS requirement to quote URIs.
var hlsURI = regexp.MustCompile(`URI[ \t]*=[ \t]*(?:"([^"]*)"|([^, \t\r\n"]+))`)
var hlsURIOrQuoted = regexp.MustCompile(hlsURI.String() + `|"[^"]*"`)

// Playlist parsers and caches pass resource URLs as strings. An internal
// fragment carries reference depth, credential scope and local route provenance.
// It confers no access and is removed before sending an upstream request.
const streamPlaylistFragment = "ether-playlist-"
const maxStreamPlaylistDepth = 10

type streamPlaylistDepthKey struct{}

func playlistScope(u *url.URL) (depth int, anonymous, local, ok bool) {
	raw, ok := strings.CutPrefix(u.Fragment, streamPlaylistFragment)
	if !ok {
		return 0, false, false, false
	}
	raw, anonymous = strings.CutPrefix(raw, "anonymous-")
	raw, local = strings.CutPrefix(raw, "local-")
	depth, err := strconv.Atoi(raw)
	return depth, anonymous, local, err == nil && depth >= 0
}

func setPlaylistScope(u *url.URL, depth int, anonymous, local bool) {
	u.RawFragment = ""
	u.Fragment = streamPlaylistFragment
	if anonymous {
		u.Fragment += "anonymous-"
	}
	if local {
		u.Fragment += "local-"
	}
	u.Fragment += strconv.Itoa(depth)
}

func streamPlaylistBase(res *http.Response) *url.URL {
	depth, ok := res.Request.Context().Value(streamPlaylistDepthKey{}).(int)
	if !ok {
		return res.Request.URL
	}
	u := *res.Request.URL
	setPlaylistScope(&u, depth, streamAnonymous(res.Request), safefetch.LocalPlaybackResponse(res))
	return &u
}

func resolvePlaylistURL(base, ref *url.URL) *url.URL {
	u := base.ResolveReference(ref)
	if depth, anonymous, local, ok := playlistScope(base); ok {
		setPlaylistScope(u, depth+1, anonymous, local)
	} else if strings.HasPrefix(u.Fragment, streamPlaylistFragment) {
		// An upstream URI cannot supply its own scope.
		u.Fragment, u.RawFragment = "", ""
	}
	return u
}

// rewriteHLS resolves every URI against the final response URL after redirects,
// including encryption keys, initialization maps and rendition playlists. Tags
// such as DISCONTINUITY, BYTERANGE and MEDIA-SEQUENCE remain untouched.
func rewriteHLS(body []byte, base *url.URL, rewrite func(string) string) ([]byte, error) {
	resolve := func(raw string) (string, error) {
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		u = resolvePlaylistURL(base, u)
		if !validHTTP(u.String()) {
			return "", fmt.Errorf("unsupported HLS URI")
		}
		return rewrite(u.String()), nil
	}
	lines := strings.Split(string(body), "\n")
	// UpLynk masters put EXT-X-START before their renditions. FFmpeg
	// versions in use treat that shared tag as a media-playlist declaration
	// and reject the following EXT-X-MEDIA/STREAM-INF. Our live join position
	// is controlled by the relay reserve, so omit this optional start hint
	// on masters only; media-playlist timing and encryption stay intact.
	master := false
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-STREAM-INF:") {
			master = true
			break
		}
	}
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if master && strings.HasPrefix(trim, "#EXT-X-START:") {
			lines[i] = ""
			continue
		}
		if trim == "" {
			continue
		}
		if !strings.HasPrefix(trim, "#") {
			u, err := resolve(trim)
			if err != nil {
				return nil, err
			}
			lines[i] = u
			continue
		}
		var rewriteErr error
		lines[i] = hlsURIOrQuoted.ReplaceAllStringFunc(line, func(m string) string {
			if m[0] == '"' {
				return m
			}
			parts := hlsURI.FindStringSubmatch(m)
			raw := parts[1]
			if raw == "" {
				raw = parts[2]
			}
			if raw == "" {
				return m
			}
			u, err := resolve(raw)
			if err != nil {
				rewriteErr = err
				return m
			}
			return `URI="` + u + `"`
		})
		if rewriteErr != nil {
			return nil, rewriteErr
		}
	}
	return []byte(strings.Join(lines, "\n")), nil
}

func (s *Service) upstreamWithHeaders(ctx context.Context, raw string, r *http.Request, headers http.Header, source string, policy streamURLPolicy, resource bool, public ...http.Header) (*http.Response, error) {
	originURL, err := url.Parse(source)
	if err != nil {
		return nil, policy.requestError(err)
	}
	origin := relayOrigin(originURL)
	client := *s.o.HTTPClient
	scopeInputRedirects(&client, origin, headers, defaultUserAgent(), public...)
	forward := relayRequestHeaders(r, "Range", "If-Range", "If-None-Match", "If-Modified-Since")
	var media http.Header
	if len(public) > 0 {
		media = public[0]
	}
	s.applyStreamURLPolicy(&client, policy, resource, forward, media)
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
		if err != nil {
			return nil, policy.requestError(err)
		}
		policy.requestHeaders(req, origin, headers, media)
		applyMediaHeaders(req, forward)
		res, err := client.Do(req)
		if err == nil {
			err = policy.checkMedia(res)
		}
		err = policy.requestError(err)
		if err == nil && res.StatusCode < 500 && res.StatusCode != 429 {
			return res, nil
		}
		if res != nil {
			res.Body.Close()
		}
		if errors.Is(err, errStreamDestination) {
			return nil, Diagnose("upstream_headers", err)
		}
		if refusedInText(err) {
			return nil, err
		}
		last = err
		if last == nil {
			last = fmt.Errorf("upstream unavailable")
		}
		if attempt < 2 {
			t := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-t.C:
			}
		}
	}
	return nil, last
}

// ServeResource serves an init section or key of the session's owned
// timeline. Provider URLs are never addressable through it.
func (s *Service) ServeResource(w http.ResponseWriter, r *http.Request, id, key string, u *core.User) {
	if key == "index.m3u8" {
		s.ServePlaylist(w, r, id, u)
		return
	}
	ss, err := s.getSession(r.Context(), id, u)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	done, err := s.beginSessionDelivery(r, ss, true, true)
	if err != nil {
		writeStreamError(w, err)
		return
	}
	defer done()
	ss.mu.Lock()
	shared := ss.broadcast != nil
	lease := ss.owned
	archive := ss.catchUp
	oldInit := ss.paused.oldInit
	initPrefix := resumeInitPrefix(ss.paused.shift)
	ss.mu.Unlock()
	if archive != nil {
		if n, ok := transcode.ParseSegmentName(key); ok {
			s.serveCatchUp(w, r, ss, archive, &n)
			return
		}
		writeStreamError(w, core.ErrNotFound)
		return
	}
	if shared {
		if _, ok := deliveryInitNumber(key); ok {
			s.serveBroadcastInit(w, r, ss, key)
			return
		}
		writeStreamError(w, core.ErrNotFound)
		return
	}
	if lease == nil {
		writeStreamError(w, core.ErrNotFound)
		return
	}
	res, ok := lease.tl.resource(strings.TrimPrefix(key, initPrefix))
	if !ok && key == oldInit && oldInit != "" {
		lease.tl.mu.Lock()
		res, ok = lease.tl.resources[lease.tl.mapRes]
		lease.tl.mu.Unlock()
		if ok {
			w.Header().Set("Cache-Control", "no-store")
		}
	}
	if !ok {
		writeStreamError(w, core.ErrNotFound)
		return
	}
	core.SetMediaPaced(w, false)
	w.Header().Set("Content-Type", res.ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(res.data)))
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, max-age=60")
	}
	if r.Method != http.MethodHead {
		armWriteDeadline(w)
		w.Write(res.data)
	}
}

// resourceWriteTimeout bounds writing one buffered upstream object (up to
// 64 MiB held in memory) to the client. Servers have no WriteTimeout, so
// without it a client that stops reading would pin the buffer forever.
const resourceWriteTimeout = 5 * time.Minute

func armWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(resourceWriteTimeout))
}

package extras

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// CinemaReady checks a completed cache file or reads the first source byte.
// Intro selection never starts a cache fill and has a bounded network budget.
func (s *Service) CinemaReady(ctx context.Context, e Extra) bool {
	cfg := s.cfg()
	if !cfg.Enabled || !e.IsTrailer() || e.Source == SourceClientYouTube {
		return false
	}
	if s.cacheDir != "" && cfg.TrailerCacheMaxBytes >= 0 {
		cap := int64(cfg.TrailerCacheMaxBytes)
		if cap == 0 {
			cap = defaultTrailerCacheMaxBytes
		}
		info, err := os.Stat(filepath.Join(s.cacheDir, s.trailerGeneration(e)+".mp4"))
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= cap {
			return true
		}
	}

	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	resolved, err := s.Resolve(ctx, e)
	if err != nil {
		return false
	}
	if resolved.AudioURL != "" {
		if !s.CanStreamExtra(e) || (s.themeFFmpeg != nil && s.themeFFmpeg() == "") {
			return false
		}
		audio := resolved
		audio.URL = resolved.AudioURL
		if !s.probeTrailer(ctx, audio) {
			return false
		}
	}
	return s.probeTrailer(ctx, resolved)
}

// DirectTrailer prepares a request-scoped source relay for an explicit play.
func (s *Service) DirectTrailer(ctx context.Context, e Extra, serveSplit http.HandlerFunc) (mime, generation string, serve http.HandlerFunc, err error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	source, err := s.Resolve(ctx, e)
	if err != nil {
		return "", "", nil, err
	}
	if source.AudioURL != "" && serveSplit != nil && s.CanStreamExtra(e) {
		return "video/mp4", s.trailerGeneration(e), serveSplit, nil
	}
	if source.AudioURL != "" || source.Container != "mp4" || !s.probeTrailer(ctx, source) {
		return "", "", nil, core.ErrNotAvailable
	}
	return "video/mp4", s.trailerGeneration(e), func(w http.ResponseWriter, r *http.Request) {
		current := source
		if !current.Expires.IsZero() && !s.now().Before(current.Expires) {
			var err error
			current, err = s.Resolve(r.Context(), e)
			if err != nil || current.AudioURL != "" || current.Container != "mp4" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		}
		resp, err := s.openTrailerHTTP(r.Context(), current, r.Method, r.Header.Get("Range"))
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		defer resp.Body.Close()
		if v := resp.Header.Get("Content-Range"); v != "" {
			w.Header().Set("Content-Range", v)
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			w.WriteHeader(resp.StatusCode)
			return
		}
		for _, name := range []string{"Content-Length", "Accept-Ranges"} {
			if v := resp.Header.Get(name); v != "" {
				w.Header().Set(name, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method == http.MethodGet {
			if _, err := io.Copy(w, resp.Body); err != nil {
				panic(http.ErrAbortHandler)
			}
		}
	}, nil
}

func (s *Service) probeTrailer(ctx context.Context, source Resolved) bool {
	resp, err := s.openTrailerHTTP(ctx, source, http.MethodGet, "bytes=0-0")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return false
	}
	var first [1]byte
	_, err = io.ReadFull(resp.Body, first[:])
	return err == nil
}

// openTrailerHTTP opens the source through the extras egress policy without
// filling the cache. Upstream failure bodies are kept away from clients.
func (s *Service) openTrailerHTTP(ctx context.Context, source Resolved, method, byteRange string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, source.URL, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return nil, core.ErrNotAvailable
	}
	for name, value := range source.Headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := s.httpClient(trailerTransferTimeout).Do(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		if resp.ContentLength != 0 {
			return resp, nil
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if byteRange != "" {
			return resp, nil
		}
	}
	resp.Body.Close()
	return nil, fmt.Errorf("trailer source returned HTTP %d", resp.StatusCode)
}

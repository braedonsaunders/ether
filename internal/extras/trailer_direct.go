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
	return s.tryTrailerSources(ctx, e, false, func(source Resolved) error {
		if source.AudioURL != "" {
			if !s.CanStreamExtra(e) || (s.themeFFmpeg != nil && s.themeFFmpeg() == "") {
				return core.ErrNotAvailable
			}
			audio := source
			audio.URL = source.AudioURL
			if !s.probeTrailer(ctx, audio) {
				return core.ErrNotAvailable
			}
		}
		if !s.probeTrailer(ctx, source) {
			return core.ErrNotAvailable
		}
		return nil
	}) == nil
}

// tryTrailerSources tries variants of the same Discover extra in cache order.
// A signed URL resolving successfully does not mean its media GET will work.
func (s *Service) tryTrailerSources(ctx context.Context, e Extra, fresh bool, try func(Resolved) error) error {
	if e.Source != SourcePlexDiscover {
		var source Resolved
		var err error
		if fresh && e.Source == SourceCommand {
			source, err = s.resolveCommandURL(ctx, e, true)
		} else {
			source, err = s.Resolve(ctx, e)
		}
		if err != nil {
			return err
		}
		return try(source)
	}
	variants, err := s.resolveDiscoverVariants(ctx, e)
	if err != nil {
		return err
	}
	lastErr := core.ErrNotAvailable
	seen := make(map[string]bool, len(variants))
	for _, variant := range variants {
		source, err := variant.resolve(ctx)
		if err == nil {
			if seen[source.URL] {
				continue
			}
			seen[source.URL] = true
			err = try(source)
		}
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

// DirectTrailer relays a fresh source on each media request. The returned
// handler keeps neither signed URLs nor media bytes between requests.
func (s *Service) DirectTrailer(e Extra, allowURL func(string) bool) (string, func(http.ResponseWriter, *http.Request) error) {
	return s.trailerGeneration(e), func(w http.ResponseWriter, r *http.Request) error {
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		return s.tryTrailerSources(ctx, e, true, func(source Resolved) error {
			if source.AudioURL != "" {
				return s.serveDirectSplit(w, r, source)
			}
			byteRange := r.Header.Get("Range")
			resp, err := s.openTrailerHTTP(r.Context(), source, r.Method, byteRange, allowURL)
			if err != nil && r.Context().Err() == nil && r.Method == http.MethodGet && byteRange == "bytes=0-" {
				// A full response also satisfies playback from the beginning.
				resp, err = s.openTrailerHTTP(r.Context(), source, r.Method, "", allowURL)
			}
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			w.Header().Set("Cache-Control", "private, no-store, no-transform")
			if v := resp.Header.Get("Content-Range"); v != "" {
				w.Header().Set("Content-Range", v)
			}
			if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				for _, name := range []string{"Content-Type", "Content-Length", "Accept-Ranges", "ETag", "Last-Modified"} {
					if v := resp.Header.Get(name); v != "" {
						w.Header().Set(name, v)
					}
				}
				if w.Header().Get("Content-Type") == "" && source.Container == "mp4" {
					w.Header().Set("Content-Type", "video/mp4")
				}
			}
			w.WriteHeader(resp.StatusCode)
			if r.Method == http.MethodGet && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				if _, err := io.Copy(w, resp.Body); err != nil {
					panic(http.ErrAbortHandler)
				}
			}
			return nil
		})
	}
}

func (s *Service) probeTrailer(ctx context.Context, source Resolved) bool {
	resp, err := s.openTrailerHTTP(ctx, source, http.MethodGet, "", nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var first [1]byte
	_, err = io.ReadFull(resp.Body, first[:])
	return err == nil
}

// openTrailerHTTP opens the source through the extras egress policy without
// filling the cache. Upstream failure bodies are kept away from clients.
func (s *Service) openTrailerHTTP(ctx context.Context, source Resolved, method, byteRange string, allowURL func(string) bool) (*http.Response, error) {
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
	req.Header.Del("Range")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	client := s.httpClient(trailerTransferTimeout)
	if allowURL != nil {
		if !allowURL(source.URL) {
			return nil, core.ErrNotAvailable
		}
		guarded := *client
		checkRedirect := client.CheckRedirect
		guarded.CheckRedirect = func(next *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !allowURL(next.URL.String()) {
				return core.ErrNotAvailable
			}
			if checkRedirect != nil {
				return checkRedirect(next, via)
			}
			return nil
		}
		client = &guarded
	}
	resp, err := client.Do(req)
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

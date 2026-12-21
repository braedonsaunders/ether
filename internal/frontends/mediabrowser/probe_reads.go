package mediabrowser

import (
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

// Infuse reads a file it lists before anyone plays it: after a search it
// opens each result's detail and then GET /Videos/{id}/stream?Static=true,
// with its own Authorization header, no PlaySessionId and no PlaybackInfo
// before it. With no session for the item, that read reached the lazy
// broker, which prepared the title as for Play: one search for "Matrix"
// started eighteen source searches and debrid lookups ("prepare failed ...
// No copy was found"), each answered 404 in the end.
//
// Infuse also opens a file with no PlaybackInfo for a real play (resuming
// an item it already knows, or after Ether restarted), and that read must
// still prepare (TestInfuseStaticStreamOpensWithoutPlaybackInfo). So only a
// read that follows a search is a probe: a sessionless static GET an app
// makes with its own header, of a catalogue movie or episode that a search
// answered to the same viewer and device within probeWindow, and that the
// device has not opened. It is answered 404 at once, as the preparation
// would have ended. Each listing answers one GET; the next read prepares.
//
// A play right after the search is served from its first read when it asks
// PlaybackInfo first (every captured Infuse play does), sends a HEAD first
// (no probe was seen to), or reads a source Ether already has. Only a bare
// first GET of a source Ether would have to find looks the same as a probe.
//
// Reads that carry only a token in the URL (an external player handed the
// link, a pasted URL), local files, plugin items, Infuse-Download and every
// read with a session keep the path they had.
const (
	probeWindow = 3 * time.Minute
	// openWindow is how long after its last read a title stays opened. A
	// paused player has no session to show it is playing (rangeIdleTimeout).
	openWindow = 6 * time.Hour
)

type listingKey struct {
	viewer int64
	device string
	item   frontend.RatingKey
}

type listing struct {
	at     time.Time
	opened bool // the device plays the title; a search does not list it again
}

type searchListings struct {
	mu    sync.Mutex
	seen  *lru.Cache[listingKey, listing]
	now   func() time.Time
	cap   int
	probe func(listingKey)
}

func (s *searchListings) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// list records that a search answered items to viewer's device.
func (s *searchListings) list(viewer int64, device string, items []frontend.RatingKey) {
	if device == "" || len(items) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	at := s.clock()
	for _, item := range items {
		if item.Kind() == frontend.KindMovie || item.Kind() == frontend.KindEpisode {
			key := listingKey{viewer, device, item}
			if l, ok := s.seen.Peek(key); ok && l.opened && at.Sub(l.at) < openWindow {
				continue
			}
			s.seen.Add(key, listing{at: at})
		}
	}
}

func (s *searchListings) initLocked() {
	if s.seen == nil {
		entries := s.cap
		if entries <= 0 {
			entries = 4096
		}
		s.seen = lru.New(lru.Options[listingKey, listing]{MaxEntries: entries})
	}
}

// open records that viewer's device asked PlaybackInfo for item or was let
// through to its file: its reads are a play until openWindow passes.
func (s *searchListings) open(viewer int64, device string, item frontend.RatingKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	s.seen.Add(listingKey{viewer, device, item}, listing{at: s.clock(), opened: true})
}

// take ends and reports a listing of item to viewer's device within
// probeWindow.
func (s *searchListings) take(viewer int64, device string, item frontend.RatingKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen == nil {
		return false
	}
	key := listingKey{viewer, device, item}
	l, ok := s.seen.Peek(key)
	if !ok || l.opened || s.clock().Sub(l.at) >= probeWindow {
		return false
	}
	s.seen.Remove(key)
	return true
}

// listSearchResults records the titles a search answers to the viewer's
// device, whose file reads that follow are probes (probeWindow).
func (i *instance) listSearchResults(r *http.Request, v *frontend.Viewer, titles []frontend.Title) {
	if v == nil || len(titles) == 0 {
		return
	}
	keys := make([]frontend.RatingKey, 0, len(titles))
	for _, t := range titles {
		keys = append(keys, t.Key)
	}
	i.listings.list(v.ID, device(r).ID, keys)
}

// appHeaderRead reports a request authenticated by an app's own
// MediaBrowser header (one naming its Client), not by a URL token alone.
func appHeaderRead(r *http.Request) bool {
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		if p, _ := authhdr.MediaBrowser(r.Header.Get(header)); strings.TrimSpace(p["Client"]) != "" {
			return true
		}
	}
	return false
}

// probeRead reports a sessionless static read that follows a search and
// would search for the source of a title its device has not opened (see
// probeWindow).
func (i *instance) probeRead(r *http.Request, req frontend.PlanRequest) bool {
	key := req.Item
	if r.Method != http.MethodGet || key == 0 || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindEpisode) ||
		key.IsLocalFileKey() || key.IsPluginKey() || key.IsLocalPersonalKey() ||
		strings.EqualFold(strings.TrimSpace(req.Device.Client), "Infuse-Download") || !appHeaderRead(r) ||
		!i.listings.take(req.Viewer.ID, req.Device.ID, key) {
		return false
	}
	held, ok := i.host.LazyStreams.(frontend.AuthenticatedHeldSource)
	return !ok || !held.HoldsSource(r.Context(), req)
}

// answerProbe answers a probe read as a failed preparation was answered,
// without the preparation.
func (i *instance) answerProbe(w http.ResponseWriter, r *http.Request, req frontend.PlanRequest) {
	if i.listings.probe != nil {
		i.listings.probe(listingKey{req.Viewer.ID, req.Device.ID, req.Item})
	}
	slog.Info("static read with no PlaybackInfo answered without preparing", "component", "mediabrowser",
		"frontend", string(i.protocol), "client", req.Device.Client, "key", int64(req.Item), "method", safeHTTPMethod(r.Method))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Error processing request.", http.StatusNotFound)
}

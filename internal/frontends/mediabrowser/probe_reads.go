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
// Every recorded play by a Jellyfin or Emby app (Infuse, Swiftfin, Findroid,
// Jellyfin for Android TV, Streamyfin, JellyCon, the Emby SDK: the profiles
// in internal/conform/profiles) posts PlaybackInfo for the item first, and
// the player then reads the file. So a static read an app makes with its
// own header for a catalogue movie or episode that its device has not asked
// PlaybackInfo for (playIntentTTL) is a probe, and it is answered 404 at
// once, as the preparation would have ended, without preparing anything.
//
// Reads that carry only a token in the URL (an external player handed the
// link, a pasted URL), local files, plugin items, Infuse-Download and every
// read with a session keep the path they had.
const playIntentTTL = 6 * time.Hour

type playIntentKey struct {
	viewer int64
	device string
	item   frontend.RatingKey
}

type playIntents struct {
	mu    sync.Mutex
	seen  *lru.Cache[playIntentKey, time.Time]
	now   func() time.Time
	cap   int
	probe func(playIntentKey)
}

func (p *playIntents) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// note records that viewer's device asked PlaybackInfo for item.
func (p *playIntents) note(viewer int64, device string, item frontend.RatingKey) {
	if device == "" || item == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		entries := p.cap
		if entries <= 0 {
			entries = 4096
		}
		p.seen = lru.New(lru.Options[playIntentKey, time.Time]{MaxEntries: entries})
	}
	p.seen.Add(playIntentKey{viewer, device, item}, p.clock())
}

// recent reports a PlaybackInfo for item from viewer's device within
// playIntentTTL.
func (p *playIntents) recent(viewer int64, device string, item frontend.RatingKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.seen == nil {
		return false
	}
	at, ok := p.seen.Peek(playIntentKey{viewer, device, item})
	return ok && p.clock().Sub(at) < playIntentTTL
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

// probeRead reports a sessionless static read that would prepare a
// catalogue title no PlaybackInfo asked for (see playIntentTTL).
func (i *instance) probeRead(r *http.Request, viewer *frontend.Viewer, dev frontend.Device, key frontend.RatingKey) bool {
	if viewer == nil || key == 0 || (key.Kind() != frontend.KindMovie && key.Kind() != frontend.KindEpisode) ||
		key.IsLocalFileKey() || key.IsPluginKey() || key.IsLocalPersonalKey() ||
		strings.EqualFold(strings.TrimSpace(dev.Client), "Infuse-Download") || !appHeaderRead(r) {
		return false
	}
	return !i.playIntents.recent(viewer.ID, dev.ID, key)
}

// answerProbe answers a probe read as a failed preparation was answered,
// without the preparation.
func (i *instance) answerProbe(w http.ResponseWriter, r *http.Request, viewer *frontend.Viewer, dev frontend.Device, key frontend.RatingKey) {
	if i.playIntents.probe != nil {
		i.playIntents.probe(playIntentKey{viewer.ID, dev.ID, key})
	}
	slog.Info("static read with no PlaybackInfo answered without preparing", "component", "mediabrowser",
		"frontend", string(i.protocol), "client", dev.Client, "key", int64(key), "method", safeHTTPMethod(r.Method))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "Error processing request.", http.StatusNotFound)
}

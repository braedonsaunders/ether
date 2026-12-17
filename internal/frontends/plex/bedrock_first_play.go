package plex

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

const (
	// playIntentProbeWait caps non-queue play probes and the version work
	// associated with a queue probe.
	playIntentProbeWait = 4 * time.Second
	// playIntentVersionWait bounds the extra wait for header probes on other
	// versions after Auto's probe, on queue and pre-play metadata reads.
	playIntentVersionWait = 1500 * time.Millisecond
	// playIntentActiveQueueWindow bounds how long a client's active PlayQueue
	// classifies a lean pre-play /library/metadata/<id> fetch as play intent
	// for the selected or upcoming queue item.
	playIntentActiveQueueWindow = 30 * time.Minute
	// playIntentSelectedJoinWindow bounds how long a full metadata fetch for
	// the currently selected queue item joins an in-flight play probe right
	// after POST /playQueues without turning later detail-page browsing into a
	// play probe.
	playIntentSelectedJoinWindow = 30 * time.Second
)

const (
	queuePlayProbeWait          = 8 * time.Second
	androidTVQueuePlayProbeWait = time.Second
)

func plexFireTV(pr *Request) bool {
	return pr != nil && (frontend.IsFireTV(pr.Product, pr.Device) || frontend.IsFireTV("", pr.Model))
}

func preferFireTVSource(caps frontend.ClientCaps) frontend.ClientCaps {
	// A Fire TV 4K Max fetched 20–25 MB remux segments at roughly
	// 49–84 Mbps and repeatedly emptied its buffer. Give Auto enough
	// headroom for bitrate peaks and gaps between segment requests.
	// Apply this only to release selection, where oversized releases
	// remain fallbacks. The delivery decision uses the original caps.
	if strings.EqualFold(caps.Product, "Plex for Amazon FireTV") && caps.MaxBitrateKbps == 0 && !caps.NoVideoTranscode {
		caps.MaxBitrateKbps = 40_000
	}
	return caps
}

// Queue item IDs survive re-centering and ownership changes.
type queueProbeKey struct {
	userID   int64
	clientID string
	itemID   int64
}

// queueProbeWaits keeps the first play-intent deadline for each item and client.
type queueProbeWaits struct {
	mu    sync.Mutex
	items *lru.Cache[queueProbeKey, time.Time]
}

func (w *queueProbeWaits) deadline(key queueProbeKey, now time.Time, wait time.Duration) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.items == nil {
		w.items = lru.New(lru.Options[queueProbeKey, time.Time]{MaxEntries: 4 * frontend.MaxPlayQueues})
	}
	if deadline, ok := w.items.Get(key); ok {
		return deadline
	}
	deadline := now.Add(wait)
	w.items.Add(key, deadline)
	return deadline
}

type activePrepareObserver interface {
	HasActivePrepare(*frontend.User, frontend.RatingKey, frontend.ClientCaps) bool
}

// plexPlayHeaderProber can wait for a probe already reading the selected
// file. It leaves discovery, validation and source opening in the play flight.
type plexPlayHeaderProber interface {
	ProbePlexPlayHeaders(context.Context, *frontend.User, frontend.RatingKey, frontend.ClientCaps, string, bool) error
}

// probePlayIntent shares one header deadline across the queue item's
// pre-play reads. Each response renders using its own request context.
func (s *Server) probePlayIntent(ctx context.Context, pr *Request, t *frontend.Title, itemID int64, play *playRequest) bool {
	if pr == nil || pr.User == nil || t == nil || !isPlayable(t.Type) || s.isExpKindKey(t.Key) || s.playback() == nil || libraryToolClient(pr) {
		return false
	}
	if isRokuClient(pr.Platform, pr.Product) {
		return true
	}
	_, _, exact := s.mediaInfoWithSource(ctx, pr, t)
	if !exact && googleTVStreamer(pr) && (play == nil || pr.ProfileExtra == "") {
		return s.joinActivePrepare(ctx, pr, t)
	}
	caps := s.clientCapsForKey(pr, t.Key)
	var release string
	if play != nil {
		selector := s.resolveVariantSelection(ctx, pr, play)
		if isReleaseChoice(selector) || (play.mediaIndex > 0 && selector == "" && play.requestedPart == 0) {
			return true
		}
		if !frontend.IsAutoVersionSelector(selector) {
			offer, _ := s.issuedVersion(s.playIdentityFor(pr, t.Key), selector)
			release = frontend.ExactVersionRelease(selector, offer)
			if release == "" {
				release = selector
			}
			if offer.Release.ID == release {
				ctx = frontend.WithExactReleaseChoice(ctx, offer.Release)
			}
		}
		caps = play.sourceSelectionCaps()
	}
	if !s.cfg().Transcode.VideoTranscodingOff() {
		caps = preferFireTVSource(caps)
	}
	wait := queuePlayProbeWait
	if !exact && (plexFireTV(pr) || strings.EqualFold(pr.Product, "Plex for Android (TV)")) {
		wait = androidTVQueuePlayProbeWait
	}
	deadline := s.queueProbeWaits.deadline(queueProbeKey{pr.User.ID, pr.ClientID, itemID}, time.Now(), wait)
	probeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if probeCtx.Err() != nil {
		return true
	}
	var autoProbe func(context.Context) error
	if !exact || release != "" {
		switch prober := s.playback().(type) {
		case plexPlayHeaderProber:
			autoProbe = func(c context.Context) error {
				return prober.ProbePlexPlayHeaders(c, pr.User, t.Key, caps, release, true)
			}
		case frontend.PlayMetadataProber:
			autoProbe = func(c context.Context) error {
				return prober.ProbePlayMetadata(frontend.WithQueuePlayProbe(c), pr.User, t.Key, caps)
			}
		case frontend.MetadataProber:
			autoProbe = func(c context.Context) error {
				return prober.ProbeMetadata(c, pr.User, t.Key, caps)
			}
		default:
			return false
		}
	}
	s.runPlayIntentProbes(probeCtx, pr, t, autoProbe, playIntentProbeWait, playIntentVersionWait)
	return true
}

func googleTVStreamer(pr *Request) bool {
	if !strings.EqualFold(pr.Product, "Plex for Android (TV)") {
		return false
	}
	for _, name := range []string{pr.Model, pr.Device} {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "kirkwood", "google tv streamer", "google tv streamer (4k)":
			return true
		}
	}
	return false
}

// joinActivePrepare waits bounded on an already-running foreground Prepare
// flight for this client and title so a metadata read arriving during playback
// startup receives the probed streams rather than an estimate (#758). It never
// starts a probe or runs version discovery.
func (s *Server) joinActivePrepare(ctx context.Context, pr *Request, t *frontend.Title) bool {
	if pr == nil || pr.User == nil || t == nil || !isPlayable(t.Type) || s.isExpKindKey(t.Key) || s.playback() == nil || libraryToolClient(pr) {
		return false
	}
	obs, ok := s.playback().(activePrepareObserver)
	if !ok {
		return false
	}
	caps := s.clientCapsForKey(pr, t.Key)
	if !obs.HasActivePrepare(pr.User, t.Key, caps) {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, playIntentProbeWait)
	defer cancel()
	switch prober := s.playback().(type) {
	case plexPlayHeaderProber:
		_ = prober.ProbePlexPlayHeaders(probeCtx, pr.User, t.Key, caps, "", false)
	case frontend.PlayMetadataProber:
		_ = prober.ProbePlayMetadata(probeCtx, pr.User, t.Key, caps)
	default:
		return false
	}
	return true
}

// playIntentFirstPlay handles a player's pre-play or startup-time
// /library/metadata/<id> fetch:
//   - for non-Plezy clients, uses the queue item's shared probe deadline for
//     the selected item or its immediate next episode on lean requests;
//   - outside those queue requests, waits briefly for any active Prepare.
//
// Ordinary detail browsing returns false immediately without starting a
// foreground probe.
func (s *Server) playIntentFirstPlay(ctx, reqCtx context.Context, pr *Request, t *frontend.Title, q url.Values) bool {
	if pr == nil || pr.User == nil || t == nil || libraryToolClient(pr) || s.isExpKindKey(t.Key) {
		return false
	}
	if _, _, exact := s.mediaInfoWithSource(ctx, pr, t); exact {
		return false
	}
	if reqCtx == nil {
		reqCtx = ctx
	}
	if plezyClient(pr) || s.queues == nil {
		return s.joinActivePrepare(reqCtx, pr, t)
	}
	detailPage := metadataOptionOn(q.Get("includeRelated")) || metadataOptionOn(q.Get("includeExtras"))
	maxAge := playIntentActiveQueueWindow
	if detailPage {
		maxAge = playIntentSelectedJoinWindow
	}
	role, previous, itemID := s.queues.ActiveQueueRole(pr.User.ID, pr.ClientID, t.Key, maxAge)
	switch role {
	case 1:
		reqCtx = frontend.WithExplicitPlay(reqCtx)
	case 2:
		if detailPage || t.Key.Kind() != frontend.KindEpisode || previous.Kind() != frontend.KindEpisode {
			return s.joinActivePrepare(reqCtx, pr, t)
		}
		reqCtx = frontend.WithNextEpisodePreparation(reqCtx, previous)
	default:
		return s.joinActivePrepare(reqCtx, pr, t)
	}
	return s.probePlayIntent(reqCtx, pr, t, itemID, nil)
}

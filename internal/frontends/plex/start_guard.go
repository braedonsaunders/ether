package plex

import (
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/go-chi/chi/v5/middleware"
)

const (
	stallTextDV    = "This version couldn't start in Dolby Vision on this device. Play it again to watch it in HDR10, or choose another version, such as 1080p."
	stallTextOther = "This version can't play on this device. Choose another version, such as 1080p."
	stallTextAudio = "This device couldn't play this version's surround audio. Play it again to hear it in stereo."
)

func appleTVDV81Remux(info frontend.MediaInfo, d frontend.Decision, caps frontend.ClientCaps) bool {
	return d.Kind == frontend.DecisionRemux && d.VideoCopy && d.Container == frontend.ContainerFMP4 &&
		!d.StripDolbyVision && frontend.CanCopyDV81InFMP4HLS(info.Video(), caps)
}

// A failed opening request may produce no Plex timeline at all. Track startup
// on the encoder binding so a later seek or an older request cannot set a hint.
type dv81Opening struct {
	mu       sync.Mutex
	playlist bool
	segment  bool
	failed   bool
}

func (s *Server) watchDV81Opening(w http.ResponseWriter, r *http.Request, e *transcodeEntry, playlist bool) (http.ResponseWriter, func()) {
	opening := e.requested.dv81Opening
	if opening == nil || r.Method != http.MethodGet {
		return w, func() {}
	}
	wrapped := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	return wrapped, func() {
		opening.mu.Lock()
		defer opening.mu.Unlock()
		if opening.failed || opening.segment || (playlist && opening.playlist) {
			return
		}
		switch wrapped.Status() {
		case http.StatusOK, http.StatusPartialContent:
			if wrapped.BytesWritten() == 0 {
				return
			}
			if playlist {
				opening.playlist = true
			} else {
				opening.segment = true
			}
		case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			if r.Context().Err() != nil {
				return
			}
			if current, ok := s.transcodes.get(e.id); ok && current.requested.dv81Opening == opening {
				opening.failed = true
				s.starts.Remember(frontend.StartHintKey{UserID: e.userID, ClientID: e.clientID, Key: e.key}, frontend.StartHDR10, s.now())
			}
		}
	}
}

// guardedStart reports whether stalled-start protection covers a session:
// Non-AVC video, Dolby Vision sources, Plex for iOS, and Plex for Android
// when its stream carries Dolby or DTS audio.
func guardedStart(pr *Request, v *frontend.StreamInfo, d frontend.Decision) bool {
	if v != nil && (v.DolbyVision || startupNonAVC(v, d)) {
		return true
	}
	if segmentedSurround(pr, d) {
		return true
	}
	return pr != nil && frontend.HasQuirk(pr.Product, pr.Platform, pr.Device, pr.Model, pr.Version, "plex-ios-hdr10-base")
}

func startupNonAVC(v *frontend.StreamInfo, d frontend.Decision) bool {
	codec := d.VideoCodec
	if d.VideoCopy || d.Kind == frontend.DecisionDirectPlay {
		codec = v.Codec
	}
	return codec != "" && codec != "h264"
}

// segmentedSurround checks the delivered codec. A player can stall on
// surround audio regardless of whether Ether copied or encoded it.
func segmentedSurround(pr *Request, d frontend.Decision) bool {
	return plexAndroidClient(pr) && d.Kind != frontend.DecisionDirectPlay && frontend.IsSurroundAudioCodec(d.AudioCodec)
}

// checkStartStall feeds one timeline to the guard. It returns the
// termination text when this client's start stalled and remembers an
// applicable video or audio fallback for the next start.
func (s *Server) checkStartStall(pr *Request, key frontend.RatingKey, state string, offset time.Duration, encoders []*transcodeEntry) string {
	if s.transcoder() == nil || pr == nil || pr.User == nil {
		return ""
	}
	now := s.now()
	for _, e := range encoders {
		if !e.started {
			continue
		}
		id := e.id
		out, ok := s.plexHLSSession(id)
		if !ok {
			s.starts.Forget(id)
			continue
		}
		live, ok := s.sessionRuntime().ObserveStart(s.ctx, out, id)
		if !ok {
			continue
		}
		info := live.Info()
		v := info.Video()
		d := live.Decision()
		if !guardedStart(pr, v, d) {
			continue
		}
		base := max(e.offset, offset)
		if !s.starts.Observe(id, state, offset, live.RequestedPosition()-base, now) {
			continue
		}
		s.log.Warn("playback start stalled: segments delivered but the player never advanced",
			"key", key, "client", pr.ClientID, "product", pr.Product, "platform", pr.Platform, "session", id,
			"position", offset, "requested", live.RequestedPosition(), "videoCopy", d.VideoCopy, "stripDolbyVision", d.StripDolbyVision, "audioCopy", d.AudioCopy, "audio", d.AudioCodec)
		if v != nil && d.VideoCopy && v.DolbyVision && !d.StripDolbyVision && frontend.HasHDR10Base(v, e.caps) &&
			!e.caps.OwnerPlayback.DV && !e.caps.OwnerPlayback.DVProfiles {
			s.starts.Remember(frontend.StartHintKey{UserID: pr.User.ID, ClientID: pr.ClientID, Key: key}, frontend.StartHDR10, now)
			return stallTextDV
		}
		if pr.ClientID != "" && segmentedSurround(pr, d) && !e.caps.OwnerPlayback.SupportsAudio(d.AudioCodec) {
			s.starts.Remember(frontend.StartHintKey{UserID: pr.User.ID, ClientID: pr.ClientID, Key: key}, frontend.StartStereo, now)
			return stallTextAudio
		}
		return stallTextOther
	}
	return ""
}

// A decision or implicit start is parsed again after waiting for a source.
// Take the fallback once and keep it on the request for both plans.
func (s *Server) parseStartRequest(r *http.Request) (playRequest, error) {
	p, err := s.parsePlayRequest(r)
	pr := FromContext(r.Context())
	if err == nil && r.Method == http.MethodGet && pr.User != nil && pr.ClientID != "" {
		key := frontend.StartHintKey{UserID: pr.User.ID, ClientID: pr.ClientID, Key: p.key}
		pr.startFallback = s.starts.Take(key, s.now())
		if pr.startFallback != 0 {
			p.applyStartFallback(pr.startFallback)
		}
	}
	return p, err
}

func (p *playRequest) applyStartFallback(f frontend.StartFallback) {
	p.startFallback = f
	for _, caps := range []*frontend.ClientCaps{&p.caps, p.sourceLimits} {
		if f&frontend.StartHDR10 != 0 && !(caps.DolbyVision && (caps.OwnerPlayback.DV || caps.OwnerPlayback.DVProfiles)) {
			caps.DolbyVisionBaseOnly = true
		}
		if f&frontend.StartStereo != 0 {
			caps.SegmentedSurroundOff = true
		}
	}
}

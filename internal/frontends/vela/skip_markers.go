package vela

import (
	"context"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// skipMarkers is PlaybackPlan.markers: SkipMarker[] where SkipMarker is
// {kind: "intro"|"credits", startSeconds, endSeconds, final?}, on the plan's
// timeline in seconds. It is the same data Plex serves as Marker elements
// (chapters, the marker cache and plugin sources), read from local storage
// only: no fetch, alignment or detection runs here. A stacked title plays as
// one source, so ranges are already on the whole title's timeline. final is
// set only on the last credits range when the source marks it as the tail,
// exactly as Plex sets final="1". Nil (field omitted) means no claim.
func (i *instance) skipMarkers(ctx context.Context, key frontend.RatingKey, media frontend.MediaInfo, recapPreview bool) []object {
	if i.host.SkipMarkers == nil || key == 0 || media.Estimated || media.Duration <= 0 {
		return nil
	}
	ranges, _ := i.host.SkipMarkers.CachedMarkers(ctx, key, media)
	return skipMarkerWire(ranges, media.Duration, recapPreview)
}

// skipMarkerKind reports whether the app can label a marker kind. Apps
// before client.features.recapPreviewMarkers labelled any unknown kind as
// credits, so they get intro and credits only. Only credits can be final.
func skipMarkerKind(kind string, recapPreview bool) bool {
	switch kind {
	case "intro", "credits":
		return true
	case "recap", "preview":
		return recapPreview
	}
	return false
}

func skipMarkerWire(ranges []frontend.MarkerRange, duration time.Duration, recapPreview bool) []object {
	ranges = append([]frontend.MarkerRange(nil), ranges...)
	sort.SliceStable(ranges, func(a, b int) bool { return ranges[a].StartMS < ranges[b].StartMS })
	lastCredits := -1
	for n, r := range ranges {
		if r.Type == "credits" {
			lastCredits = n
		}
	}
	var out []object
	for n, r := range ranges {
		if !skipMarkerKind(r.Type, recapPreview) || r.StartMS < 0 || r.EndMS <= r.StartMS || r.EndMS > duration.Milliseconds() {
			continue
		}
		m := object{"kind": r.Type, "startSeconds": float64(r.StartMS) / 1000, "endSeconds": float64(r.EndMS) / 1000}
		if r.Final && n == lastCredits {
			m["final"] = true
		}
		out = append(out, m)
	}
	return out
}

// refreshSessionSkipMarkers re-reads locally cached markers after the app
// warmed them for a playing title. The warm event carries the playback
// session id, not the Vela session id, so it matches the viewer and title.
// The plan is republished only when the marker list changed, and never changes
// the source or seek generation: the player keys its loaded item on those, so
// bumping them would reload the video.
func (i *instance) refreshSessionSkipMarkers(ctx context.Context, s *playSession, viewerID int64, item frontend.RatingKey) {
	if i.host.SkipMarkers == nil {
		return
	}
	s.mu.Lock()
	if s.skipMarkersRefreshBlockedLocked() || s.viewer != viewerID || s.item != item {
		s.mu.Unlock()
		return
	}
	media, source, seek := s.media, s.source, s.seek
	recapPreview := s.client.Features.RecapPreviewMarkers
	s.mu.Unlock()

	ranges, err := i.host.SkipMarkers.CachedMarkers(ctx, item, media)
	if err != nil {
		return
	}
	markers := skipMarkerWire(ranges, media.Duration, recapPreview)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.skipMarkersRefreshBlockedLocked() || s.viewer != viewerID || s.item != item || s.source != source || s.seek != seek || s.media.Duration != media.Duration {
		return
	}
	current, _ := s.plan["markers"].([]object)
	if slices.EqualFunc(current, markers, maps.Equal[object, object]) {
		return
	}
	setSkipMarkers(s.plan, markers)
	s.publish("plan")
}

// skipMarkersRefreshBlockedLocked excludes sessions that are ending, live,
// previews or mid-command from a marker refresh.
func (s *playSession) skipMarkersRefreshBlockedLocked() bool {
	return !s.ended.IsZero() || s.stopping || s.goingLive || s.commandActive ||
		s.channelID != "" || s.archive != nil || s.plan["purpose"] == "preview" || s.plan["media"] == "audio" ||
		s.item == 0 || s.media.Estimated || s.media.Duration <= 0
}

// setSkipMarkers writes or clears PlaybackPlan.markers.
func setSkipMarkers(plan object, markers []object) {
	if len(markers) == 0 {
		delete(plan, "markers")
		return
	}
	plan["markers"] = markers
}

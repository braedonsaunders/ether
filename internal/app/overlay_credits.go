package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/markers"
)

// Only inspect the viewer's remembered cut. Never resolve a release, open
// the video or download subtitles while building artwork.
func (a *App) overlayCreditsScene(ctx context.Context, u *core.User, t *core.Title) string {
	if a.playback == nil || u == nil || t == nil || t.Type != core.TypeMovie || ctx.Err() != nil {
		return ""
	}
	info, release, _, ok := a.playback.ResumedVersionForTitle(ctx, u, t, core.ClientCaps{})
	if !ok || info.Estimated || info.Duration <= 0 {
		return ""
	}
	if scene := markers.ChapterCreditsScene(info); scene != "" {
		return scene
	}
	if a.subtitles == nil || a.markers == nil {
		return ""
	}
	start, ok := a.markers.CachedCreditsStart(ctx, t.Key, info)
	if !ok {
		return ""
	}
	info.Streams = (subtitleSurface{app: a}).CachedReleaseSidecars(ctx, t, u, info, release)
	if cues, ok := a.markerDialogue(ctx, t.Key, info); ok && len(markers.StingersFromDialogue(cues, start, info.Duration)) > 0 {
		return "unknown"
	}
	return ""
}

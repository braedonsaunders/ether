package core

import (
	"context"
	"slices"
)

// LiveRecoveryCodecs chooses targets supported by the live HLS encoder and player.
func (c ClientCaps) LiveRecoveryCodecs() (video, audio string) {
	videos := c.DeliveryVideoCodecs()
	for _, codec := range []string{"h264", "hevc"} {
		if len(videos) == 0 || slices.Contains(videos, codec) {
			video = codec
			break
		}
	}
	if len(c.TranscodeAudioCodecs) > 0 {
		c.AudioCodecs = c.TranscodeAudioCodecs
	}
	for _, codec := range []string{"aac", "ac3", "eac3"} {
		if len(c.AudioCodecs) == 0 || c.SupportsAudio(codec) {
			audio = codec
			break
		}
	}
	return video, audio
}

type liveAppKey struct{}

// WithLiveApp names the client app (frontend surface id such as "plex" or
// "jellyfin") a Live TV request is served to, so the owner's per-app channel
// visibility applies. Requests without an app (the owner console) see every
// channel; viewer access rules apply either way.
func WithLiveApp(ctx context.Context, app string) context.Context {
	return context.WithValue(ctx, liveAppKey{}, app)
}

// LiveApp returns the app WithLiveApp recorded, or "".
func LiveApp(ctx context.Context) string {
	app, _ := ctx.Value(liveAppKey{}).(string)
	return app
}

type guideInTimeKey struct{}

// WithGuideInTime marks a read of the guide that somebody looks at. It waits a
// few seconds at most for own channels whose schedule is still being made, and
// then answers with the channels it has. Whoever keeps the answer or goes through
// it page by page doesn't set it: they would take a missing channel for an empty
// one.
func WithGuideInTime(ctx context.Context) context.Context {
	return context.WithValue(ctx, guideInTimeKey{}, true)
}

// GuideInTime reports whether WithGuideInTime was set on ctx.
func GuideInTime(ctx context.Context) bool { return ctx.Value(guideInTimeKey{}) != nil }

type liveHandoverKey struct{}

// WithLiveHandover marks a Live TV tune as a caller-coordinated handover
// (for example, a multiview tile upgrade or in-place replan). While set,
// live playout keeps the replaced tile session running until the caller stops
// it after the new stream is ready.
func WithLiveHandover(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveHandoverKey{}, true)
}

// LiveHandover reports whether WithLiveHandover was set on ctx.
func LiveHandover(ctx context.Context) bool {
	v, _ := ctx.Value(liveHandoverKey{}).(bool)
	return v
}

type liveMovedKey struct{}

// WithLiveMoved marks a Stop that ends this server's part of a play that goes
// on at another one. Nothing is announced or recorded as ended.
func WithLiveMoved(ctx context.Context) context.Context {
	return context.WithValue(ctx, liveMovedKey{}, true)
}

// LiveMoved reports whether WithLiveMoved was set on ctx.
func LiveMoved(ctx context.Context) bool {
	v, _ := ctx.Value(liveMovedKey{}).(bool)
	return v
}

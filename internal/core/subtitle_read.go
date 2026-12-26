package core

import "context"

type subtitleReadKey struct{}

// WithSubtitleRead marks playback subtitle extraction as background media I/O.
func WithSubtitleRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, subtitleReadKey{}, true)
}

func IsSubtitleRead(ctx context.Context) bool {
	return ctx.Value(subtitleReadKey{}) == true
}

// SubtitleWindowRangeSize bounds each transport subtitle probe range.
const SubtitleWindowRangeSize = 8 << 20

type subtitleWindowReadKey struct{}

// WithSubtitleWindowRead marks bytes demanded by an active, bounded
// subtitle window request. Video playback still has priority.
func WithSubtitleWindowRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, subtitleWindowReadKey{}, true)
}

func IsSubtitleWindowRead(ctx context.Context) bool {
	return ctx.Value(subtitleWindowReadKey{}) == true
}

type subtitleTrackReadKey struct{}

// WithSubtitleTrackRead marks the reading of a whole subtitle track, one small
// read for each line all over the file. Where the file lies on Ether's own disk
// the film that plays from it goes first.
func WithSubtitleTrackRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, subtitleTrackReadKey{}, true)
}

func IsSubtitleTrackRead(ctx context.Context) bool {
	return ctx.Value(subtitleTrackReadKey{}) == true
}

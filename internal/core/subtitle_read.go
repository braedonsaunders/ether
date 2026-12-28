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

type awaitedTextKey struct{}

// WithAwaitedText marks the reads for the text of a place that a viewer has asked for.
// He waits for it as he does for the picture, so it comes before all reading ahead.
// Subtitles that are pictures are asked for in windows, and are awaited just so. Seek
// previews are not: they give way to a film that plays.
func WithAwaitedText(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitedTextKey{}, true)
}

func IsAwaitedText(ctx context.Context) bool {
	return ctx.Value(awaitedTextKey{}) == true || IsSubtitleWindowRead(ctx) || IsAwaitedTextRun(ctx)
}

type awaitedTextRunKey struct{}

// WithAwaitedTextRun is WithAwaitedText for a response that reads the film from a place
// on to pick the text out of it, some ten megabytes in a row.
func WithAwaitedTextRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, awaitedTextRunKey{}, true)
}

func IsAwaitedTextRun(ctx context.Context) bool {
	return ctx.Value(awaitedTextRunKey{}) == true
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

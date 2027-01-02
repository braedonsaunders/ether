package core

import (
	"context"
	"net/http"
	"time"
)

// StartupRecoveryReason prefixes the decision when Ether applies startup limits.
const StartupRecoveryReason = "Used compatibility settings after a playback startup problem"

// PlaybackMediaDelivered reports whether a response has written playback
// media bytes. Callers that need a complete response check that separately.
func PlaybackMediaDelivered(method string, media bool, status int, written int64) bool {
	return method == http.MethodGet && media && written > 0 &&
		(status == http.StatusOK || status == http.StatusPartialContent)
}

type startupSegmentKey struct{}

type oneFileKey struct{}

// WithOneFile marks a film that is sent as one long response, and not in pieces.
func WithOneFile(ctx context.Context) context.Context {
	return context.WithValue(ctx, oneFileKey{}, true)
}

func OneFile(ctx context.Context) bool { return ctx.Value(oneFileKey{}) != nil }

// FilmLeaver is a film that its viewer may have left, of an app that doesn't say which
// device it is.
type FilmLeaver struct {
	ID     string
	Client string        // the player it plays on
	App    string        // the list or sign-in of that player
	Busy   bool          // something of it is being sent
	LeftIn time.Duration // until it counts as left, if nobody asks for it until then
}

// WriteParts writes p in small parts, so that a slow app which still takes something is told
// apart from one that takes nothing.
func WriteParts(p []byte, write func([]byte) (int, error)) (n int, err error) {
	for {
		m, err := write(p[n:min(len(p), n+64<<10)])
		n += m
		if err != nil || n >= len(p) || m == 0 {
			return n, err
		}
	}
}

type placeLaterKey struct{}

// WithPlaceLater lets a film open one above the limits of its viewer: whoever asks for it
// ends what that viewer has left once the film is open, or gives the film up.
func WithPlaceLater(ctx context.Context) context.Context {
	return context.WithValue(ctx, placeLaterKey{}, true)
}

func PlaceLater(ctx context.Context) bool { return ctx.Value(placeLaterKey{}) != nil }

type pressedKey struct{}

// WithPressed notes when a request to play came in. Of two, the later one is the press that
// counts, however long each took to be looked at.
func WithPressed(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, pressedKey{}, at)
}

// Pressed is that time, or now where nobody noted it.
func Pressed(ctx context.Context, now time.Time) time.Time {
	if at, ok := ctx.Value(pressedKey{}).(time.Time); ok && at.Before(now) {
		return at
	}
	return now
}

type askedFromKey struct{}

// WithAskedFrom notes the address a piece of a stream is asked for from. A player that
// changes networks goes on with its stream from another one.
func WithAskedFrom(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, askedFromKey{}, ip)
}

// AskedFrom is that address, or "" where nobody noted it.
func AskedFrom(ctx context.Context) string {
	ip, _ := ctx.Value(askedFromKey{}).(string)
	return ip
}

// WithStartupSegment records completion of the next video segment response.
func WithStartupSegment(ctx context.Context, complete func()) context.Context {
	return context.WithValue(ctx, startupSegmentKey{}, complete)
}

// NoteStartupSegmentDelivered runs after the full segment reaches the client writer.
func NoteStartupSegmentDelivered(ctx context.Context) {
	if complete, ok := ctx.Value(startupSegmentKey{}).(func()); ok {
		complete()
	}
}

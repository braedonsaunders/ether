package frontend

import (
	"context"
	"errors"
	"os"
)

// ErrSideClipPreparing means the side clip is still downloading into its
// cache; the client asks again shortly.
var ErrSideClipPreparing = errors.New("side clip preparing")

// SideClips opens a viewer's side clip: one YouTube video downloaded once by
// the owner's yt-dlp into its own bounded cache. ErrNotAvailable means the
// server cannot fetch clips (no resolver, no disk cache).
type SideClips interface {
	OpenSideClip(ctx context.Context, videoID string, maxHeight int) (*os.File, string, error)
}

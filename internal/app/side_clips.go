package app

import (
	"context"
	"errors"
	"os"

	"github.com/braedonsaunders/ether/internal/extras"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// sideClipSurface adapts the side clip extras service to the frontend contract.
type sideClipSurface struct{ clips *extras.Service }

func (s sideClipSurface) OpenSideClip(ctx context.Context, videoID string, maxHeight int) (*os.File, string, error) {
	if s.clips == nil || !s.clips.CommandAvailable() {
		return nil, "", frontend.ErrNotAvailable
	}
	cached, err := s.clips.SideClip(ctx, videoID, maxHeight)
	switch {
	case errors.Is(err, extras.ErrCachePreparing):
		return nil, "", frontend.ErrSideClipPreparing
	case errors.Is(err, extras.ErrSideClipInvalid), extraCacheBypass(err):
		return nil, "", frontend.ErrNotAvailable
	case err != nil:
		return nil, "", err
	}
	f, err := s.clips.OpenCachedTrailer(cached)
	return f, cached.MIMEType, err
}

// sideClips is nil when the server has no disk cache for clips.
func (a *App) sideClipSurface() frontend.SideClips {
	if a.sideClips == nil {
		return nil
	}
	return sideClipSurface{clips: a.sideClips}
}

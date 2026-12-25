package extras

import (
	"context"
	"errors"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
)

// ErrSideClipInvalid is a side clip request that does not name a YouTube video.
var ErrSideClipInvalid = errors.New("side clip: not a YouTube video id")

// SideClipCacheMaxBytes bounds the side clip cache, which is separate from
// the trailer cache so clips and trailers never evict each other.
const SideClipCacheMaxBytes int64 = 256 << 20

// SideClipConfig is the extras configuration a side clip service runs with:
// the owner's resolver (yt-dlp) and timeouts, its own cache bound, and on
// whether or not trailers are, since a viewer chose the clip themself.
func SideClipConfig(c config.Extras) config.Extras {
	c.Enabled = true
	c.TrailerCacheMaxBytes = SideClipCacheMaxBytes
	return c
}

// SideClipHeights are the quality caps a viewer can pick; 0 keeps the
// trailer ladder (up to 1080p). Each height is cached as its own file, and
// a height YouTube lacks rounds down, never up.
var SideClipHeights = []int{0, 144, 240, 360, 480, 720, 1080, 1440, 2160}

// SideClipMaxSeconds is how much of a clip is kept: the first three minutes,
// the longest a YouTube Short runs. Brain rot gameplay loops, so a long
// upload still works, while a full-length film can't be stored as a clip.
const SideClipMaxSeconds = 180

// SideClip fills (or reuses) the cached MP4 of one YouTube video through the
// same yt-dlp fetch and bounded cache trailers use, no taller than maxHeight
// (one of SideClipHeights). The download runs detached: when ctx ends first
// the result is ErrCachePreparing and a later call finds the finished file.
func (s *Service) SideClip(ctx context.Context, videoID string, maxHeight int) (CachedTrailer, error) {
	if !ValidateSiteKey("YouTube", videoID) || !slices.Contains(SideClipHeights, maxHeight) {
		return CachedTrailer{}, ErrSideClipInvalid
	}
	cached, err := s.cachedExtra(ctx, Extra{Title: "Side clip", Subtype: "clip", Site: "YouTube", SiteKey: videoID, Source: SourceCommand, maxHeight: maxHeight, maxSeconds: SideClipMaxSeconds}, true)
	if err != nil && ctx.Err() != nil {
		return CachedTrailer{}, ErrCachePreparing
	}
	return cached, err
}

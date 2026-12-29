package frontend

import "strings"

const (
	wideCardArtworkPrefix = "widecard-v1:"
	// wideDesignPrefix and a version up to the next colon mark a card drawn by
	// the owner's design.
	wideDesignPrefix = "design-"
)

// WideCardArtwork wraps an authorized backdrop or landscape thumb descriptor
// so image reads composite a 16:9 wide card (backdrop + logo or title) while
// preserving the underlying descriptor's visibility and membership checks.
func WideCardArtwork(img Image) Image {
	if (img.Kind != ImageBackdrop && img.Kind != ImageThumb) || img.Path == "" ||
		strings.HasPrefix(img.Path, wideCardArtworkPrefix) || strings.HasPrefix(img.Path, rankedArtworkPrefix) {
		return img
	}
	img.Width, img.Height = 960, 540
	prefix := wideCardArtworkPrefix
	if img.WideVersion != "" {
		prefix += wideDesignPrefix + img.WideVersion + ":"
	}
	img.Path = prefix + img.Path
	img.Tag = prefix + img.Tag
	img.BlurHash, img.ThumbHash = "", ""
	return img
}

// UnwrapWideCardArtwork removes the wide-card presentation prefix and rejects
// malformed or nested variants so callers always authorize the base descriptor.
// The version of the owner's design is no part of what is authorized.
func UnwrapWideCardArtwork(img Image) (Image, bool, error) {
	if !strings.HasPrefix(img.Path, wideCardArtworkPrefix) {
		return img, false, nil
	}
	if img.Kind != ImageBackdrop && img.Kind != ImageThumb {
		return Image{}, false, ErrUnauthorized
	}
	prefix := wideCardArtworkPrefix
	rawPath := strings.TrimPrefix(img.Path, prefix)
	img.WideVersion = ""
	if design, ok := strings.CutPrefix(rawPath, wideDesignPrefix); ok {
		version, base, found := strings.Cut(design, ":")
		if !found || version == "" {
			return Image{}, false, ErrUnauthorized
		}
		img.WideVersion, rawPath = version, base
		prefix += wideDesignPrefix + version + ":"
	}
	if rawPath == "" ||
		strings.HasPrefix(rawPath, wideCardArtworkPrefix) ||
		strings.HasPrefix(rawPath, rankedArtworkPrefix) ||
		!strings.HasPrefix(img.Tag, prefix) {
		return Image{}, false, ErrUnauthorized
	}
	img.Path = rawPath
	img.Tag = strings.TrimPrefix(img.Tag, prefix)
	return img, true, nil
}

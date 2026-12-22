package discovery

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

// ArtworkSelection contains shared selection facts; adapters own image URLs.
type ArtworkSelection = frontend.DiscoveryArtworkSelection

// SelectArtwork never waits for localization or remote catalogue/image work.
func (d *Features) SelectArtwork(ctx context.Context, viewer *core.User, t *core.Title, lang string) ArtworkSelection {
	out := ArtworkSelection{Title: t}
	if d == nil || d.Overlays == nil || viewer == nil || t == nil {
		return out
	}
	cfg, _ := d.Overlays.Settings(ctx)
	out.Enabled = cfg.Enabled
	out.PinnedChildPath = d.Overlays.PinnedChildArtworkPath(ctx, t)
	out.ReleaseFrame = cfg.Enabled && cfg.StatusFrame != nil && cfg.StatusFrame.Enabled
	if cfg.Enabled && (t.Type != core.TypeEpisode || cfg.BadgesOnEpisodes()) && cfg.Localize && d.Localize != nil && lang != "" {
		if localized, pending := d.cachedLocalized(t, lang, true); pending {
			out.LocalizationPending = true
			// Retry this page shortly without advancing the shared Home epoch.
			responseexpiry.Note(ctx, time.Now().Add(time.Second))
			return out
		} else if localized != nil {
			out.Title = localized
		}
	}
	var version string
	versionLoaded := false
	overlayVersion := func() string {
		if !versionLoaded {
			version, out.ReleaseLabel = d.Overlays.VersionWithReleaseLabel(ctx, viewer, out.Title, lang)
			versionLoaded = true
		}
		return version
	}
	slot, path := frontend.ImagePoster, out.Title.PosterPath
	if out.Title.Type == core.TypeEpisode {
		slot, path = frontend.ImageStill, out.Title.StillPath
	}
	owner := d.Overlays.OwnerArtworkVersion(ctx, out.Title, slot) != ""
	hasBase := path != "" || out.PinnedChildPath != "" || owner
	hasOverlays := cfg.Enabled && (out.Title.Type != core.TypeEpisode || cfg.BadgesOnEpisodes())
	customPosters := d.Overlays.CustomPostersEnabled() && (out.Title.Type == core.TypeMovie || out.Title.Type == core.TypeShow)
	if hasOverlays && hasBase || customPosters {
		out.PosterVersion = overlayVersion()
	}
	if cfg.Enabled {
		_, out.BackdropPath, out.BackdropPinned = d.Overlays.PathsWithBackdropPin(ctx, viewer, out.Title, lang)
		if out.BackdropPath != "" && out.BackdropPath != t.BackdropPath {
			out.BackdropVersion = overlayVersion()
		}
		if out.Title.LogoPath != "" {
			out.LogoVersion = overlayVersion()
		}
	}
	return out
}

// PrepareArtwork performs bounded localization for an authorized image read.
// Versioning precedes rendering, so protocol adapters can retain conditional GET.
func (d *Features) PrepareArtwork(ctx context.Context, viewer *core.User, t *core.Title, lang string) (*core.Title, string, error) {
	if d == nil || d.Overlays == nil {
		return nil, "", core.ErrNotFound
	}
	cfg, _ := d.Overlays.Settings(ctx)
	if cfg.Enabled && (t.Type != core.TypeEpisode || cfg.BadgesOnEpisodes()) && cfg.Localize && d.Localize != nil {
		if v, _ := d.cachedLocalized(t, lang, false); v != nil {
			t = v
		} else {
			bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
			v, err := d.Localize(bounded, t, lang)
			cancel()
			if err == nil && v != nil {
				t = v
			}
		}
	}
	return t, d.Overlays.Version(ctx, viewer, t, lang), nil
}

func (d *Features) RenderArtwork(ctx context.Context, viewer *core.User, t *core.Title, kind, lang string) ([]byte, string, error) {
	return d.RenderArtworkSized(ctx, viewer, t, kind, lang, 0)
}

func (d *Features) RenderArtworkSized(ctx context.Context, viewer *core.User, t *core.Title, kind, lang string, width int) ([]byte, string, error) {
	if d == nil || d.Overlays == nil {
		return nil, "", core.ErrNotFound
	}
	switch kind {
	case "backdrop":
		return d.Overlays.Backdrop(ctx, viewer, t, lang)
	case "logo":
		return d.Overlays.Logo(ctx, t)
	default:
		return d.Overlays.PosterSized(ctx, viewer, t, lang, width)
	}
}

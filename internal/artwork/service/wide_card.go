package service

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/artwork/selection"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
)

type titledBackdropLookup interface {
	TitledBackdrop(ctx context.Context, key core.RatingKey) (path, lang string)
}

func (a Source) defaultLanguage() string {
	if a.DefaultLanguage != nil {
		return a.DefaultLanguage()
	}
	return ""
}

// readWideCard resolves Wide card / Hero artwork in priority order:
//  0. The owner's Poster Studio design for wide cards, for a descriptor that
//     carries its version. A hero carries none and stays clean.
//  1. Existing titled landscape art in the viewer language (TMDB language-tagged
//     backdrop or connected provider landscape thumb such as fanart.tv),
//     skipping Tier 1 when the title has an owner/manual or pinned backdrop.
//  2. Server-composited clean backdrop + clearLogo via Overlays.WideCard.
//  3. Clean typography fallback via Overlays.WideCard when no clearLogo exists.
func (a Source) readWideCard(
	ctx context.Context,
	req frontend.ArtworkRequest,
	wcBase frontend.Image,
	img frontend.Image,
	transform frontend.ArtworkTransform,
	viewerLang string,
) ([]byte, string, error) {
	sourceWidth := artworkSourceWidth(transform)
	if transform.Height > 0 && transform.Width == 0 {
		sourceWidth = max(sourceWidth, (transform.Height*16+8)/9)
	}
	fetchWidth := kitimages.PosterWidthBucket(max(960, sourceWidth))

	var title *core.Title
	if req.Item != 0 && !req.Item.IsPluginKey() && !a.isPersonalKey(req.Item) &&
		(req.Item.Kind() == core.KindMovie || req.Item.Kind() == core.KindShow) {
		authCtx := frontend.WithArtworkKinds(frontend.WithoutArtworkMetadata(ctx), map[string]bool{wcBase.Kind: true})
		entries, _, err := a.entries(authCtx, req)
		if err != nil {
			return nil, "", err
		}
		var matched *frontendArtworkEntry
		for i := range entries {
			if frontend.SameImage(entries[i].image, wcBase) {
				matched = &entries[i]
				break
			}
		}
		if matched == nil {
			return nil, "", core.ErrUnauthorized
		}
		if t, terr := a.title(ctx, req.Item); terr == nil && t != nil {
			title = t
		}
		if title != nil && wcBase.WideVersion != "" {
			if data, ct, ok := a.studioWideCard(ctx, req, title, viewerLang, fetchWidth); ok {
				return a.transform(ctx, img.Path, data, ct, transform)
			}
		}
		if title != nil && !a.hasCustomBackdrop(ctx, req, *matched, title) {
			viewerLocale := selection.EffectiveLocale(viewerLang, a.defaultLanguage())
			var thumbs []core.ArtworkImageFile
			if a.WideArt != nil {
				var pending bool
				if thumbs, pending = a.WideArt(ctx, title); pending {
					// The answer may change this card; nothing may keep it.
					kitimages.MarkNoStore(ctx)
				}
			}
			if titledPath := a.titledLandscapePath(ctx, title, viewerLocale, thumbs); titledPath != "" {
				if data, ct, rerr := a.remote(ctx, titledPath, fetchWidth); rerr == nil && len(data) > 0 && len(data) <= MaxImageBytes {
					return a.transform(ctx, img.Path, data, ct, transform)
				}
			}
		}
	}

	source := frontend.ArtworkTransform{Width: fetchWidth}
	backdropBytes, ct, err := a.Read(ctx, req, wcBase, source)
	if err != nil {
		return nil, "", err
	}
	if a.Discovery == nil || a.Discovery.Overlays == nil {
		return a.transform(ctx, img.Path, backdropBytes, ct, transform)
	}
	var logoBytes []byte
	logoCtx := frontend.WithArtworkKinds(frontend.WithoutArtworkMetadata(ctx), map[string]bool{frontend.ImageLogo: true})
	if entries, _, lerr := a.entries(logoCtx, req); lerr == nil {
		for _, entry := range entries {
			if entry.image.Kind != frontend.ImageLogo {
				continue
			}
			if lb, _, rerr := a.readEntry(logoCtx, req, entry, 500); rerr == nil && len(lb) > 0 && len(lb) <= MaxImageBytes {
				logoBytes = lb
				break
			}
		}
	}
	var titleText string
	if title != nil {
		titleText = title.Title
	} else if req.Item != 0 {
		if t, terr := a.title(ctx, req.Item); terr == nil && t != nil {
			titleText = t.Title
		}
	}
	composited, outCT, err := a.Discovery.Overlays.WideCard(ctx, backdropBytes, logoBytes, titleText, sourceWidth)
	if err != nil {
		return nil, "", err
	}
	return a.transform(ctx, img.Path, composited, outCT, transform)
}

// studioWideCard draws the card by the owner's Poster Studio design, when that
// has one for wide cards. A card that cannot be drawn falls back to the plain
// one, which nothing may keep: it goes out under the design's version.
func (a Source) studioWideCard(ctx context.Context, req frontend.ArtworkRequest, title *core.Title, viewerLang string, width int) ([]byte, string, bool) {
	if a.Discovery == nil || !experience.TitleAllowedContext(ctx, a.Visibility.Policy, req.Viewer, title) {
		return nil, "", false
	}
	studio, ok := a.Discovery.Overlays.(interface {
		HasWideCard(context.Context, *core.Title) bool
		LandscapeCard(context.Context, *core.User, *core.Title, string, int) ([]byte, string, error)
	})
	if !ok || !studio.HasWideCard(ctx, title) {
		return nil, "", false
	}
	data, ct, err := studio.LandscapeCard(ctx, req.Viewer, title, selection.EffectiveLocale(viewerLang, a.defaultLanguage()), width)
	if err != nil || len(data) == 0 || len(data) > MaxImageBytes {
		kitimages.MarkNoStore(ctx)
		return nil, "", false
	}
	return data, ct, true
}

func (a Source) hasCustomBackdrop(ctx context.Context, req frontend.ArtworkRequest, entry frontendArtworkEntry, title *core.Title) bool {
	if entry.ownerKind != "" || title.ManualArtwork&core.ManualBackdrop != 0 {
		return true
	}
	if a.Discovery != nil && experience.TitleAllowedContext(ctx, a.Visibility.Policy, req.Viewer, title) {
		selected := a.Discovery.SelectArtwork(ctx, req.Viewer, title, req.Device.Language)
		if selected.BackdropPinned {
			return true
		}
	}
	return false
}

// titledLandscapePath picks the wide picture with the title on it: TMDB's and
// connected providers' variants together with thumbs, else what the catalogue
// has stored, else one of thumbs alone.
func (a Source) titledLandscapePath(ctx context.Context, title *core.Title, viewerLocale string, thumbs []core.ArtworkImageFile) string {
	if title == nil || viewerLocale == "" {
		return ""
	}
	pick := func(variants *frontend.ArtworkImages) string {
		var all frontend.ArtworkImages
		if variants != nil {
			all = *variants
		}
		all.Thumbs = append(slices.Clip(all.Thumbs), thumbs...)
		path, _ := selection.PickTitledLandscape(viewerLocale, &all, validRemoteArtwork)
		return path
	}
	if a.CachedVariants != nil {
		if variants, ready := a.CachedVariants(title, viewerLocale); ready && variants != nil {
			if path := pick(variants); path != "" {
				return path
			}
		}
	}
	if a.Variants != nil {
		if variants, ready := a.Variants(title, viewerLocale); ready && variants != nil {
			if path := pick(variants); path != "" {
				return path
			}
		}
	}
	if validRemoteArtwork(title.TitledBackdropPath) && selection.MatchesViewerLocale(viewerLocale, title.TitledBackdropLanguage) {
		return title.TitledBackdropPath
	}
	if lookup, ok := a.Catalog.(titledBackdropLookup); ok {
		if path, lang := lookup.TitledBackdrop(ctx, title.Key); validRemoteArtwork(path) && selection.MatchesViewerLocale(viewerLocale, lang) {
			return path
		}
	}
	return pick(nil)
}

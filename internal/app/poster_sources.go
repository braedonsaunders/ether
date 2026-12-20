package app

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/overlays"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

func (a *App) posterSources(ctx context.Context) overlays.PosterSources {
	p := a.cfg.Read().Posters.Normalize()
	out := overlays.PosterSources{Order: p.Order}
	if len(out.Order) == 0 {
		// Older configs gave owner artwork priority and used TMDB as the
		// final fallback even when a poster service was selected.
		if p.Source != "" && p.Source != "owner" && p.Source != "tmdb" {
			out.Order = []string{"owner", p.Source, "tmdb"}
		} else {
			out.Order = []string{"owner", "tmdb"}
		}
	}
	add := func(id, label, search string, configured bool) {
		out.Sources = append(out.Sources, overlays.PosterSource{
			ID: id, Label: label, Configured: configured,
			Setup: "/services/overview?search=" + url.QueryEscape(search),
		})
	}
	for _, source := range a.catalog.MetadataSources().All() {
		if source.Capabilities().Images {
			label, search := posterSourceLabel(source)
			add(string(source.ID()), label, search, source.Configured())
		}
	}
	ownerConfigured := p.AssetFolder != ""
	if !ownerConfigured && a.artwork != nil {
		count, _, _, _ := a.artwork.OwnerStatus()
		ownerConfigured = count > 0
	}
	if !ownerConfigured && a.catalog != nil {
		ownerConfigured, _ = a.catalog.HasManualArtwork(ctx, frontend.ImagePoster)
	}
	add("owner", "Your posters", "PosterFlow", ownerConfigured && (p.OwnerEnabled == nil || *p.OwnerEnabled))
	accounts := p.Accounts.Entries()
	for _, provider := range []struct{ id, name string }{
		{"postersplus", "PostersPlus"}, {"xrdb", "XRDB"}, {"betterposters", "BetterPosters"},
		{"rpdb", "RPDB"}, {"custom", "Custom posters"},
	} {
		add(provider.id, provider.name, provider.name, accounts[provider.id].Enabled)
	}
	return out
}

func posterSourceLabel(source core.MetadataSource) (string, string) {
	switch source.ID() {
	case core.MetadataTMDB:
		return "TMDB", "TMDB"
	case core.MetadataTVDB:
		return "TVDB", "TheTVDB"
	default:
		name := core.MetadataSourceName(source)
		return name, name
	}
}

func (a *App) orderedOwnerPosterVersion(ctx context.Context, t *core.Title) string {
	if (t.Type != core.TypeMovie && t.Type != core.TypeShow) || a.artwork == nil || !slices.Contains(a.cfg.Read().Posters.Order, "owner") {
		return ""
	}
	return a.artwork.OwnerArtworkVersionContext(ctx, t, frontend.ImagePoster)
}

func (a *App) readRegisteredPoster(ctx context.Context, id string, t *core.Title, fallback string, width int) ([]byte, string, error) {
	if id == "owner" {
		if a.artwork == nil {
			return nil, "", core.ErrNotAvailable
		}
		return a.artwork.ReadTitleOwnerArtwork(ctx, t, frontend.ImagePoster)
	}
	source := a.catalog.MetadataSources().Get(core.MetadataSourceID(id))
	if source == nil || !source.Configured() {
		return nil, "", core.ErrNotAvailable
	}
	if source.ID() == core.MetadataTMDB && artwork.ValidPath(fallback) {
		return a.images.GetCatalogPoster(ctx, t, fallback, "", width)
	}
	if artwork.IsCachedArtworkOnly(ctx) {
		return nil, "", core.ErrNotAvailable
	}
	images := a.sourceArtworkVariants(ctx, t, source)
	if images != nil {
		for _, poster := range images.Posters {
			if data, ct, err := a.readRegisteredPosterImage(ctx, id, poster.FilePath, width); err == nil {
				return data, ct, nil
			}
		}
	}
	return nil, "", core.ErrNotFound
}

func (a *App) readRegisteredPosterImage(ctx context.Context, id, path string, width int) ([]byte, string, error) {
	if pluginID, ok := strings.CutPrefix(id, adapters.PluginMetadataSourcePrefix); ok && !artwork.ValidPath(path) {
		return a.readPluginArtworkForPlugin(ctx, pluginID, path)
	}
	return a.images.GetCatalogPoster(ctx, nil, path, "", width)
}

func (a *App) generatedPosterFallback(ctx context.Context, t *core.Title, width int) ([]byte, string, error) {
	if p, ok := artwork.ForTitle(t); ok {
		p.Width = width
		return a.titlePosters().Title(ctx, p)
	}
	return nil, "", core.ErrNotFound
}

func (a *App) explicitPosterRatings(ctx context.Context) []string {
	if a.overlays != nil {
		if settings, err := a.overlays.Settings(ctx); err == nil && settings.Enabled && settings.Ratings {
			return settings.RatingSources
		}
	}
	return nil
}

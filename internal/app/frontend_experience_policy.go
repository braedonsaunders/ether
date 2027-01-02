package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
)

// experienceVisibility binds host sources. Library selection lives in experience.BindVisibility.
func experienceVisibility(policy experience.AccessPolicy, get func(context.Context, core.RatingKey) (*core.Title, error), available func(context.Context, []core.Title) []core.Title, sessions func() []*core.PlaySession, libraries []experience.Library) experience.Visibility {
	return experience.BindVisibility(policy, get, available, sessions, libraries)
}

// viewerTitleAllowed is shared by the viewer's title flags. Local movie
// admission uses the same file membership, library rules and safety checks as
// detail, before falling back to the general catalogue for other titles.
func (a *App) viewerTitleAllowed(ctx context.Context, u *core.User, key core.RatingKey, visibility experience.Visibility, stored bool) bool {
	if u == nil {
		return false
	}
	if key.IsPluginKey() {
		return a.pluginFavoriteAllowed(ctx, u, key)
	}
	if a.isPersonalLocalKey(key) {
		return a.localPersonalFavoriteAllowed(ctx, u, key)
	}
	if a.catalog == nil {
		return false
	}
	local, err := a.viewerLocalMovies(ctx, u, []core.RatingKey{key})
	if _, admitted := local[key]; admitted || err != nil {
		return err == nil && admitted
	}
	ctx = core.WithCatalogViewer(ctx, u)
	get := a.catalog.Get
	if stored {
		get = a.catalog.CachedGet
		visibility.GetTitle = get
	}
	title, err := get(ctx, key)
	return err == nil && title != nil && title.Key == key && visibility.Visible(ctx, u, title)
}

func (a *App) viewerTitleKeysCached(ctx context.Context, u *core.User, keys []core.RatingKey, visibility experience.Visibility) (map[core.RatingKey]bool, error) {
	allowed, err := experience.FavoriteAllowedTitleKeys(ctx, u, keys, visibility, a.catalog.CachedGetMany)
	if err != nil {
		return nil, err
	}
	var unresolved []core.RatingKey
	for _, key := range keys {
		if !allowed[key] && key.Kind() == core.KindMovie {
			unresolved = append(unresolved, key)
		}
	}
	local, err := a.viewerLocalMovies(ctx, u, unresolved)
	if err != nil {
		return nil, err
	}
	for key := range local {
		allowed[key] = true
	}
	return allowed, nil
}

func (a *App) pluginParentsFor(protocol core.Protocol) func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	return func(ctx context.Context, u *core.User, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		if u == nil || a.pluginsRT == nil || a.pluginsRT.kindCatalog == nil {
			return nil, nil
		}
		catalog := a.pluginsRT.kindCatalog
		views, err := catalog.ItemsMany(core.WithCatalogViewer(ctx, u), keys)
		if err != nil {
			return nil, err
		}
		app := string(protocol)
		if protocol == designerProtocol {
			app = ""
		}
		granted := a.pluginLibraryGrants(core.WithLiveApp(ctx, app), catalog, u, views)
		parents := make(map[core.RatingKey]core.Title, len(views))
		showAdult := a.cfg.Read().Plugins.ShowAdultContent
		for k, v := range views {
			if !granted[k] || v.Title.Key != k || (protocol == designerProtocol && v.Library.Present.AdapterOnly) {
				continue
			}
			if !showAdult {
				r, err := a.pluginsRT.mgr.Get(ctx, v.Library.PluginID)
				if err != nil || r.Manifest.MarketplaceAdult() {
					continue
				}
			}
			parents[k] = v.Title
		}
		return parents, nil
	}
}

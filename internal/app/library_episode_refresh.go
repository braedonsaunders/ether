package app

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

func libraryHasEpisodeOrders(lib core.Library) bool {
	return !lib.IsPluginBacked() && (lib.MediaType == core.TypeShow || lib.MediaType == "")
}

// refreshLibraryEpisodeOrders runs only from explicit refresh actions. A
// library refresh publishes headers; a title refresh publishes a full tree.
func (a *App) refreshLibraryEpisodeOrders(ctx context.Context, lib core.Library) error {
	if a.catalog == nil || !libraryHasEpisodeOrders(lib) {
		return nil
	}
	f := libraryAccessFilter(lib)
	f.Type = core.TypeShow
	q := core.BrowseQuery{Filter: f, Sort: core.SortKey, NoTotal: true, Limit: 200}
	for {
		page, err := a.catalog.Browse(catalog.WithPublishedMetadata(ctx), q)
		if err != nil {
			return err
		}
		if len(page.Items) == 0 {
			return nil
		}
		for _, show := range page.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			// A provider miss is local to this show; keep its previous
			// publication and continue with the rest of the library.
			if err := a.catalog.RefreshEpisodeOrder(ctx, show.Key); err != nil && !errors.Is(err, core.ErrNotAvailable) && !errors.Is(err, core.ErrNotFound) {
				return err
			}
		}
		q.AfterKey = page.Items[len(page.Items)-1].Key
	}
}

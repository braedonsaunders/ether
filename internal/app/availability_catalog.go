package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/availability"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// Keep optional catalogue contracts by embedding the concrete catalogue. The
// admin mirror and feed matcher still use the unfiltered catalogue.
type availabilityCatalog struct {
	*catalog.Catalog
	availability *availability.Service
	// Section pages that read this catalogue directly exclude held titles in SQL.
	stepAside *experience.StepAside
	app       *App
	protocol  core.Protocol
}

func (c *availabilityCatalog) Browse(ctx context.Context, q core.BrowseQuery) (core.Page, error) {
	var err error
	if q.PlaylistSource != nil {
		source := *q.PlaylistSource
		source.Filter, err = c.availability.PagingFilter(ctx, source.Filter)
		if err != nil {
			return core.Page{}, err
		}
		q.PlaylistSource = &source
	}
	q.Filter, err = c.availability.PagingFilter(ctx, q.Filter)
	if err != nil {
		return core.Page{}, err
	}
	q.Filter = c.withStepAside(ctx, q.Filter)
	if q.Filter.Type == core.TypeEpisode {
		if uid := core.CatalogViewerID(ctx); uid > 0 && c.app != nil && c.app.episodeorder != nil {
			hidden, err := c.app.episodeorder.HiddenSpecials(ctx, &core.User{ID: uid})
			if err != nil {
				return core.Page{}, err
			}
			q.Filter.ExcludeKeys = append(append([]core.RatingKey(nil), q.Filter.ExcludeKeys...), hidden...)
		}
		ctx = core.WithPublishedAvailability(ctx)
	}
	if c.app != nil && q.PlaylistSource == nil && (q.Filter.Type == core.TypeSeason || q.Filter.Type == core.TypeEpisode) {
		policy := surfaceViewerPolicy{app: c.app}
		indexed, fallback, err := policy.IndexedSeasonFilter(ctx)
		if err != nil {
			return core.Page{}, err
		}
		if fallback {
			if q.Limit <= 0 {
				q.Limit = 50
			}
			q.Offset = max(q.Offset, 0)
			return frontend.PageFilteredChildren(ctx, q, c.Catalog.Browse, func(ctx context.Context, items []core.Title) ([]core.Title, error) {
				return policy.FilterListed(ctx, items), nil
			})
		}
		q.Filter.IndexedSeasons = indexed
	}
	return c.Catalog.Browse(ctx, q)
}

// withStepAside excludes titles held on matching servers while keeping what
// the viewer is currently playing on Ether.
func (c *availabilityCatalog) withStepAside(ctx context.Context, f core.Filter) core.Filter {
	if c.app != nil {
		return c.app.mediaServerFilter(ctx, f, c.stepAside, c.protocol)
	}
	return f
}

// BrowseAvailabilityInSQL marks pages whose availability decision was applied
// before counting and pagination.
func (c *availabilityCatalog) BrowseAvailabilityInSQL() bool { return true }
func (c *availabilityCatalog) Facet(ctx context.Context, t core.MediaType, facet string) ([]core.FacetValue, error) {
	return c.FacetFilter(ctx, core.Filter{Type: t}, facet)
}
func (c *availabilityCatalog) FacetFilter(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f, err := c.availability.PagingFilter(ctx, f)
	if err != nil {
		return nil, err
	}
	// Facet counts (the first-letter jump bar above all) must count the same
	// titles the page lists, or Plex apps jump to the wrong offset.
	f = c.withStepAside(ctx, f)
	return c.Catalog.FacetFilter(ctx, f, facet)
}
func (c *availabilityCatalog) Children(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	ts, e := c.Catalog.Children(ctx, k)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}

// SeasonChildrenForDisplay keeps the episode rows for the explicit season
// view. The renderer applies the release gate when choosing playable media.
func (c *availabilityCatalog) SeasonChildrenForDisplay(ctx context.Context, key core.RatingKey) ([]core.Title, error) {
	items, err := c.Catalog.Children(ctx, key)
	if err != nil {
		return nil, err
	}
	return c.stepAside.FilterTV(ctx, c.Catalog.FilterVisibility(ctx, items)), nil
}

func (c *availabilityCatalog) GatedEpisodes(ctx context.Context, episodes []core.Title) []core.Title {
	waiting := c.availability.GatedEpisodes(ctx, episodes)
	return c.stepAside.FilterTV(ctx, c.Catalog.FilterVisibility(ctx, waiting))
}

func (c *availabilityCatalog) Grandchildren(ctx context.Context, k core.RatingKey) ([]core.Title, error) {
	ts, e := c.Catalog.Grandchildren(ctx, k)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterTV(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}
func (c *availabilityCatalog) Search(ctx context.Context, q string, types []core.MediaType, n int) ([]core.Title, error) {
	gf, err := c.availability.PagingFilter(ctx, core.Filter{})
	if err != nil {
		return nil, err
	}
	ts, e := c.Catalog.Search(catalog.WithGateFilter(ctx, gf), q, types, n)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterAvailable(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}
func (c *availabilityCatalog) PeopleTitles(ctx context.Context, viewer *core.User, q string, n int) ([]core.Title, error) {
	gf, err := c.availability.PagingFilter(ctx, core.Filter{})
	if err != nil {
		return nil, err
	}
	ts, e := c.Catalog.PeopleTitles(catalog.WithGateFilter(ctx, gf), viewer, q, n)
	if e != nil {
		return nil, e
	}
	return c.stepAside.FilterAvailable(ctx, c.availability.FilterDiscovery(ctx, c.Catalog.FilterVisibility(ctx, ts))), nil
}

func (c *availabilityCatalog) PersonCreditTitles(ctx context.Context, persons []int64, types []core.MediaType, limit int, facts core.TitleFacts) (map[int64][]core.PersonCredit, map[core.RatingKey]core.Title, error) {
	if core.PublishedAvailability(ctx) && core.SearchMemoFrom(ctx) != nil {
		filter, err := c.availability.PagingFilter(ctx, core.Filter{Type: core.TypeShow})
		if err != nil {
			return nil, nil, err
		}
		ctx = catalog.WithGateFilter(ctx, filter)
	}
	return c.Catalog.PersonCreditTitles(ctx, persons, types, limit, facts)
}

// LeafPage applies the same viewer and availability filter used by the
// section episode listing before reading a canonical item page.
func (c *availabilityCatalog) LeafPage(ctx context.Context, parent core.Title, f core.Filter, offset, limit int) (core.Page, bool, error) {
	f.Type = core.TypeEpisode
	f, err := c.availability.PagingFilter(ctx, f)
	if err != nil {
		return core.Page{}, true, err
	}
	f = c.withStepAside(ctx, f)
	if c.app != nil {
		indexed, fallback, err := (surfaceViewerPolicy{app: c.app}).IndexedSeasonFilter(ctx)
		if err != nil || fallback {
			return core.Page{}, err != nil, err
		}
		f.IndexedSeasons = indexed
	}
	return c.Catalog.LeafPage(core.WithPublishedAvailability(ctx), parent, f, offset, limit)
}

func (c *availabilityCatalog) YearFacets(ctx context.Context, f core.Filter, facet string) ([]core.FacetValue, error) {
	f, err := c.availability.PagingFilter(ctx, f)
	if err != nil {
		return nil, err
	}
	return c.Catalog.YearFacets(ctx, c.withStepAside(ctx, f), facet)
}

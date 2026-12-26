package app

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// savedPageTitles is frontend.Host.SavedPageTitles. The database counts each change that can
// take a title from somebody: to its rating, its labels, its libraries, the limits, the
// rules, and to what can be played. While the server runs a page is shown as it is for as
// long as these stay the same (Plex's homeStamp.titles).
func (a *App) savedPageTitles(ctx context.Context) (string, error) {
	if a.db == nil || a.availability == nil {
		return "", core.ErrNotAvailable
	}
	if a.availability.SectionHubGateFallback() != 0 {
		return "", core.ErrNotAvailable // some of it is counted in memory now
	}
	dialect := store.DialectOf(a.db)
	var policy, films, shows, withdrawn, left int64
	err := store.ScanRead(ctx, store.CatalogueReader(ctx, a.db), `SELECT
COALESCE((SELECT generation FROM viewer_policy_generation WHERE id=1),-1),
`+catalog.SectionHubRevisionSQL(dialect, "movie", "visibility")+`,
`+catalog.SectionHubRevisionSQL(dialect, "show", "visibility")+`,
COALESCE((SELECT SUM(visibility) FROM availability_section_hub_revision),0),
COALESCE((SELECT SUM(visibility) FROM section_hub_membership),0)`, nil, &policy, &films, &shows, &withdrawn, &left)
	if err != nil {
		return "", err
	}
	if policy < 0 {
		return "", core.ErrNotAvailable
	}
	// Another version of Ether may judge the same rating otherwise.
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d|%d", a.opts.Version, a.availability.SectionHubGatePolicy(), policy, films, shows, withdrawn, left), nil
}

// plexHolds is frontend.Host.PlexHolds.
func (a *App) plexHolds(ctx context.Context, keys []core.RatingKey, maxRating string) ([]core.RatingKey, error) {
	if a.plexMeta == nil {
		return nil, nil
	}
	return a.plexMeta.RatedAbove(ctx, keys, maxRating)
}

// plexRatedSince is frontend.Host.PlexRatedSince: Plex's own ratings are not among what
// savedPageTitles counts.
func (a *App) plexRatedSince(ctx context.Context, since time.Time, keys []core.RatingKey) (bool, error) {
	if a.plexMeta == nil {
		return false, nil
	}
	return a.plexMeta.FetchedSince(ctx, since, keys)
}

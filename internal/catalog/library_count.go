package catalog

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// CountLibraryBrowse uses the same admission predicates as a library page.
// Use a tally when its dimensions cover the filter, otherwise count through
// the source membership or the catalogue's type/release index.
func (c *Catalog) CountLibraryBrowse(ctx context.Context, f core.Filter) (int, error) {
	if f.IncludeKeys != nil && len(f.IncludeKeys) == 0 {
		return 0, nil
	}
	cfg, now := c.config(), c.now().Unix()
	c.trackBrowseGate(ctx, f, now)
	conditions, args, err := c.browseConditions(f, false, browseAllTiers, cfg, now, false, f.IncludeKeys != nil, nil)
	if err != nil {
		return 0, err
	}
	where := strings.Join(conditions, " AND ")
	if total, exact, err := c.tallyTotal(ctx, f, where, args); err != nil || exact {
		return total, err
	}

	from, scoped, sourceArgs := c.collectionBrowseScope(f)
	if len(sourceArgs) > 0 {
		conditions, args, err = c.browseConditions(scoped, false, browseAllTiers, cfg, now, false, scoped.IncludeKeys != nil, nil)
		if err != nil {
			return 0, err
		}
		where = strings.Join(conditions, " AND ")
	} else if from == "catalog_titles t" && f.IncludeKeys == nil {
		from += c.indexedBy(keysetIndex)
	}
	var count int
	err = store.ScanRead(ctx, c.metadataReader(ctx), "SELECT COUNT(*) FROM "+from+" WHERE "+where, append(sourceArgs, args...), &count)
	return count, err
}

package catalog

import "github.com/braedonsaunders/ether/internal/core"

// AllowsLocalTitleRanks reports whether catalogue rules can use the complete
// admitted local membership ordered by the persisted title key.
func (c *Catalog) AllowsLocalTitleRanks(f core.Filter, viewer int64) bool {
	return localLibrarySource(f) != "" &&
		c.libraryViewerPolicy(f, viewer, false).Passive() &&
		c.libraryViewerPolicy(f, viewer, true).Passive()
}

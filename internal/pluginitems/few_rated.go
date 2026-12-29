package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/store"
)

// Only few items with a rating are read whole and sorted: so many, and that share of the
// library. In a library where most have one a walk finds a page after a few rows. Tests
// change both.
var fewRatedItems, fewRatedShare = 10_000, 100

// fewRated names the items that a viewer with an age limit may see at all, if only few
// items of the library have a rating that low. It is the condition a page with an age limit
// has for each item's own level, whatever else its rules let in, so nothing goes that the
// page would show. A walk in the order asked for passes all the others: of a million, with
// few rated, each page looked at nearly every one.
func (s *Service) fewRated(ctx context.Context, q BrowseQuery, items int) (*browseDriver, error) {
	level := contentrating.EnforceLevelOf(q.MaxContentRating)
	most := min(fewRatedItems, items/fewRatedShare)
	if q.MaxContentRating == "" || level == contentrating.Unrated || most <= 0 {
		return nil, nil
	}
	// The index comes with the update, after the server listens.
	if ready, err := s.catalogueApplied(ctx, "pluginitems_viewer_rating_index", 1); err != nil || !ready {
		return nil, err
	}
	const rated = " FROM plugin_items WHERE library_id=? AND rating_level>0 AND rating_level<=?"
	args := []any{int64(q.LibraryID), int(level)}
	var count int
	if err := store.ScanRead(ctx, s.catalogueReader(ctx), "SELECT COUNT(*) FROM (SELECT 1"+rated+" LIMIT ?) few", append(args[:2:2], most+1), &count); err != nil {
		return nil, err
	}
	if count > most {
		return nil, nil
	}
	return &browseDriver{cteSQL: "SELECT item_ref" + rated, cteArgs: args, estCount: count}, nil
}

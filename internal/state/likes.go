package state

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// SetLikes maps a tri-state like onto the shared 0–10 viewer rating. It is a rating like any
// other, so it waits like one while the writer is held.
func (s *State) SetLikes(ctx context.Context, userID int64, key core.RatingKey, likes *bool) error {
	status, err := s.GetMany(ctx, userID, []core.RatingKey{key})
	if err != nil {
		return err
	}
	rating := core.RatingWithLikes(status[key].UserRating, likes)
	if rating == status[key].UserRating {
		return nil
	}
	return s.Rate(ctx, userID, key, rating)
}

var _ core.LikesState = (*State)(nil)

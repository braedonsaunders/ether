package mediux

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrFeedIncomplete means the provider did not return the complete day.
var ErrFeedIncomplete = errors.New("mediux: activity feed day is incomplete")

// MediaFeed lists set IDs changed on the requested UTC date. A truncated day
// cannot be used to advance a sync cursor. The shared fetcher revalidates ETags.
func (c *Client) MediaFeed(ctx context.Context, day time.Time) ([]Ref, error) {
	date := day.UTC().Format(time.DateOnly)
	body, err := c.fetch(ctx, "/feeds/media-sets/"+date, maxResponse)
	if err != nil {
		return nil, err
	}
	var response struct {
		Data []struct {
			Kind string
			ID   int64
		}
		Meta struct {
			Date       string
			TotalItems *int
			Truncated  *bool
		}
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Data == nil || response.Meta.Date != date {
		return nil, ErrUnavailable
	}
	if response.Meta.Truncated == nil || *response.Meta.Truncated || response.Meta.TotalItems == nil || *response.Meta.TotalItems != len(response.Data) {
		return nil, ErrFeedIncomplete
	}
	refs := make([]Ref, 0, len(response.Data))
	for _, item := range response.Data {
		if item.ID <= 0 {
			return nil, ErrUnavailable
		}
		kind := Kind("")
		switch item.Kind {
		case "movieSet":
			kind = Movie
		case "showSet":
			kind = Show
		case "collectionSet":
			kind = Collection
		case "gameSet":
			continue
		default:
			return nil, ErrUnavailable
		}
		refs = append(refs, Ref{Kind: kind, ID: item.ID})
	}
	return refs, nil
}

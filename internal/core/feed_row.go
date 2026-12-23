package core

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FedRelease is a release that an indexer's feed of recent releases brought, and
// when it listed it for the first time.
type FedRelease struct {
	Release
	First time.Time
}

// FeedPlace is a release that an indexer's feed of recent releases brought, by its
// ID and the indexer's, and so how far such rows have been read.
type FeedPlace struct{ ID, Source string }

// FeedIDKeys are the keys that a stored row is looked up by for each ID, such as
// "tvdb:123". No key of a name has a colon.
func FeedIDKeys(ids IDs) (names []string) {
	if ids.TMDB > 0 {
		names = append(names, fmt.Sprintf("tmdb:%d", ids.TMDB))
	}
	if ids.TVDB > 0 {
		names = append(names, fmt.Sprintf("tvdb:%d", ids.TVDB))
	}
	imdb := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ids.IMDB)), "tt")
	if n, err := strconv.ParseInt(imdb, 10, 64); err == nil && n > 0 {
		names = append(names, fmt.Sprintf("imdb:%d", n))
	}
	return names
}

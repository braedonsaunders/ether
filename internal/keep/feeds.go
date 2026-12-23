package keep

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// Feeds asks the household's feeds about a title as if they were one more indexer:
// it answers from the rows that Ether keeps of them, found by the names and IDs of
// the title, and what it finds is judged like the answer to a search. It remembers
// nothing, and causes no request.
type Feeds struct {
	Rows   func(ctx context.Context, keys []string, after *core.FeedPlace, n int) ([]core.FedRelease, *core.FeedPlace, error)
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// Anime gives the names an anime database has for a show and its parts, and
	// whether they are known at all.
	Anime func(*core.Title) ([]string, bool)
	Rank  func(ctx context.Context, titles []core.KeepSeasonEpisode, rows []core.Release, giveWay func() bool) []core.KeepSeasonReview
}

const (
	feedPage = 256 // rows read at once
	// fedFor is how long a torrent is offered after a feed listed it first, as
	// long as the list of a search counts: what did not work until then does not
	// come again with each listing.
	fedFor = 7 * 24 * time.Hour
)

// FedReleases are, for each of asks, the torrents that feeds brought and Keep
// would take for it, best first. asks are one film, or episodes of one show. The
// rows are read once for all of them, to the last one. A torrent counts until
// fedFor after any of its rows was listed first. What cannot be read is an
// error, or the Err of one title, and never an empty answer.
//
// It stops when giveWay says that somebody waits, and returns the answers it has,
// for the first of asks. The others can be asked for again.
func (f *Feeds) FedReleases(ctx context.Context, asks []core.KeepSeasonEpisode, now time.Time, giveWay func() bool) ([]core.KeepSeasonReview, error) {
	if len(asks) == 0 {
		return nil, nil
	}
	root := feedRoot(asks[0].Title)
	for _, ask := range asks {
		if feedRoot(ask.Title) != root {
			return nil, fmt.Errorf("keep: feeds are asked for titles of %d and %d at once", root, feedRoot(ask.Title))
		}
	}
	titles, err := f.Titles(ctx, []core.RatingKey{root})
	if err != nil {
		return nil, err
	}
	if len(titles) != 1 {
		return nil, core.ErrNotFound
	}
	names, known := f.names(&titles[0])
	if !known {
		return nil, fmt.Errorf("%w: the names of an anime are not loaded", core.ErrSourceUnavailable)
	}
	var found []core.FedRelease
	keys := releaseparse.TitleFeedKeys(titles[0].IDs, names)
	for after := (*core.FeedPlace)(nil); ; {
		page, next, err := f.Rows(ctx, keys, after, feedPage)
		if err != nil {
			return nil, err
		}
		found = append(found, page...)
		if after = next; after == nil {
			break
		}
		if giveWay() {
			return nil, nil
		}
	}
	return f.Rank(ctx, asks, stillOffered(found, now), giveWay), ctx.Err()
}

// stillOffered are the rows of torrents that no feed listed longer than fedFor ago.
func stillOffered(found []core.FedRelease, now time.Time) (rows []core.Release) {
	over := map[string]bool{}
	for _, r := range found {
		if hash := r.TorrentInfoHash(); hash != "" && now.Sub(r.First) >= fedFor {
			over[hash] = true
		}
	}
	for _, r := range found {
		if now.Sub(r.First) < fedFor && !over[r.TorrentInfoHash()] {
			rows = append(rows, r.Release)
		}
	}
	return rows
}

// feedRoot is the title whose names a release of t has.
func feedRoot(t *core.Title) core.RatingKey {
	if t.Type == core.TypeEpisode {
		return t.ShowKey
	}
	return t.Key
}

// names are all that a release of film or show t can have, and whether that is
// known.
func (f *Feeds) names(t *core.Title) ([]string, bool) {
	names := append([]string{t.Title, t.OriginalTitle, t.EnglishTitle}, t.AlternativeTitles...)
	if t.Type != core.TypeShow || !t.IsAnime() {
		return names, true
	}
	parts, known := f.Anime(t)
	return append(names, parts...), known
}

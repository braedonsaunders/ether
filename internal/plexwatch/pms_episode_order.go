package plexwatch

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
)

type pmsEpisodeCatalogue interface {
	MatchWatchEpisode(context.Context, core.RatingKey, catalog.WatchEpisode, bool) (core.RatingKey, error)
	WatchEpisodeTitle(context.Context, core.RatingKey) (*core.Title, error)
	WatchEpisodePlexGUID(context.Context, core.RatingKey) (string, error)
}

func (s *Servers) matchEpisode(ctx context.Context, show core.RatingKey, md pmsMetadata, refresh bool) (core.RatingKey, error) {
	if show.Kind() != core.KindShow {
		return 0, nil
	}
	cat, ok := s.catalog.(pmsEpisodeCatalogue)
	if !ok {
		return pmsEpisodeKey(show, int(md.ParentIndex), int(md.Index)), nil
	}
	remote := catalog.WatchEpisode{
		Number: core.EpisodeNumber{Season: int(md.ParentIndex), Episode: int(md.Index)},
		Title:  md.Title, AirDate: md.OriginallyAvailableAt,
	}
	remote.Order = pmsMetadataOrder(md)
	if remote.Order.Source == core.MetadataPlex {
		remote.PlexGUID = md.GUID
	}
	for _, id := range pmsIDs(md) {
		n, _ := strconv.ParseInt(id.value, 10, 64)
		switch id.source {
		case "tmdb":
			if remote.IDs.TMDB != 0 && remote.IDs.TMDB != n {
				return 0, nil
			}
			remote.IDs.TMDB = n
		case "tvdb":
			if remote.IDs.TVDB != 0 && remote.IDs.TVDB != n {
				return 0, nil
			}
			remote.IDs.TVDB = n
		case "imdb":
			if remote.IDs.IMDB != "" && remote.IDs.IMDB != id.value {
				return 0, nil
			}
			remote.IDs.IMDB = id.value
		}
	}
	key, err := cat.MatchWatchEpisode(ctx, show, remote, false)
	if err != nil || key != 0 {
		return key, err
	}
	if remote.PlexGUID != "" && s.guid != nil {
		// The separate Plex GUID verifier can also prove identity for an
		// episode with no Plex order rows, e.g. a TMDB-ordered show.
		key, err = s.guid.ExactKey(ctx, remote.PlexGUID)
		if err == nil && key.Kind() == core.KindEpisode {
			t, err := cat.WatchEpisodeTitle(ctx, key)
			if err == nil && t.ShowKey == show &&
				(remote.IDs.TMDB == 0 || t.IDs.TMDB == 0 || remote.IDs.TMDB == t.IDs.TMDB) &&
				(remote.IDs.TVDB == 0 || t.IDs.TVDB == 0 || remote.IDs.TVDB == t.IDs.TVDB) &&
				(remote.IDs.IMDB == "" || t.IDs.IMDB == "" || remote.IDs.IMDB == t.IDs.IMDB) {
				return t.Key, nil
			}
		}
	}
	if refresh {
		return cat.MatchWatchEpisode(ctx, show, remote, true)
	}
	return 0, nil
}

func pmsMetadataOrder(md pmsMetadata) core.EpisodeOrder {
	var source core.MetadataSourceID
	switch {
	case strings.HasPrefix(md.GUID, "plex://episode/"):
		source = core.MetadataPlex
	case strings.HasPrefix(md.GUID, "com.plexapp.agents.themoviedb://"):
		source = core.MetadataTMDB
	case strings.HasPrefix(md.GUID, "com.plexapp.agents.thetvdb://"):
		source = core.MetadataTVDB
	default:
		return core.EpisodeOrder{}
	}
	return core.EpisodeOrder{Source: source, Kind: core.OrderAired}
}

package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const liveSearchLimit = 100

type liveSearchSources struct {
	channels, programmes, catchUp bool
	airings                       bool
}

func planLiveSearch(r *http.Request, q frontend.ItemQuery) liveSearchSources {
	if !unscopedLibraryRequest(r) || (q.Favorite != nil && *q.Favorite) {
		return liveSearchSources{}
	}
	all := len(q.Types) == 0 && len(q.UnservedTypes) == 0
	wants := func(types ...string) bool {
		included := all
		for _, kind := range types {
			if slices.Contains(q.ExcludedTypes, frontend.MediaType(kind)) {
				return false
			}
			included = included || slices.Contains(q.UnservedTypes, kind)
		}
		return included
	}
	return liveSearchSources{
		channels:   wants("livetvchannel", "tvchannel"),
		programmes: wants("livetvprogram", "program"),
		catchUp: firstLibraryParent(r) == "" && (all || slices.Contains(q.Types, frontend.TypeShow)) &&
			!slices.Contains(q.ExcludedTypes, frontend.TypeShow),
	}
}

// liveSearchFound is what Live TV adds to a search. unnamed are the programmes
// whose shown name is not what was typed: the guide also finds a programme by
// the name of its episode and by its description.
type liveSearchFound struct {
	named, unnamed []any
}

// holdsSearchWords reports whether name holds every word of the query, each at
// the start of a word or all of them run together.
func holdsSearchWords(name, query string) bool {
	have, want := frontend.FoldSearchWords(name), frontend.FoldSearchWords(query)
	if strings.Contains(strings.Join(have, ""), strings.Join(want, "")) {
		return true
	}
	return !slices.ContainsFunc(want, func(word string) bool {
		return !slices.ContainsFunc(have, func(in string) bool { return strings.HasPrefix(in, word) })
	})
}

func (i *instance) liveSearchItems(r *http.Request, viewer *frontend.Viewer, token, query string, sources liveSearchSources) liveSearchFound {
	var out liveSearchFound
	if sources == (liveSearchSources{}) {
		return out
	}
	ctx := r.Context()
	var results frontend.LiveSearchResults
	if search, ok := i.host.LiveTV.(frontend.LiveTVSearch); ok && (sources.channels || sources.programmes) {
		found, err := search.SearchLiveTV(ctx, viewer, query, liveSearchLimit)
		if err == nil {
			results = found
		} else {
			i.logSearchSourceFailure("guide", err)
		}
	}
	if sources.channels {
		for _, c := range results.Channels {
			if dto, ok := i.channelDTO(r, token, frontend.LiveChannel{ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind, Logo: c.Logo, Rating: c.Rating, Group: c.Group}); ok {
				out.named = append(out.named, dto)
			}
		}
	}
	if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok && sources.catchUp && query != "" {
		page, err := lib.CatchUpItems(ctx, viewer, frontend.CatchUpQuery{Search: query, Limit: liveSearchLimit, Recursive: sources.airings})
		if err == nil {
			for _, item := range page.Items {
				out.named = append(out.named, i.catchUpDTO(r, item, token))
			}
		} else {
			i.logSearchSourceFailure("catch-up", err)
		}
	}
	if sources.programmes {
		for _, p := range results.Programmes {
			if dto, ok := i.programmeDTO(r, token, frontend.LiveProgramme{ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End, Title: p.Item.Title, Summary: p.Item.Summary, Rating: p.Item.Rating, EpisodeTitle: p.Item.EpisodeTitle, ShowTitle: p.Item.ShowTitle, Genres: p.Item.Genres, MediaType: p.Item.MediaType, Season: p.Item.Season, Episode: p.Item.Episode}, frontend.LiveChannel{}); ok {
				if holdsSearchWords(p.Item.Title, query) {
					out.named = append(out.named, dto)
				} else {
					out.unnamed = append(out.unnamed, dto)
				}
			}
		}
	}
	return out
}

func (i *instance) logSearchSourceFailure(source string, err error) {
	if i.host.Log != nil && !errors.Is(err, frontend.ErrNotAvailable) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		i.host.Log.Warn("mediabrowser search source unavailable", "frontend", i.protocol, "source", source, "err", err)
	}
}

func liveSearchTypesOnly(r *http.Request) bool {
	include := route.Query(r.URL.Query(), "IncludeItemTypes")
	for _, value := range include {
		for _, kind := range splitCSV(value) {
			switch strings.ToLower(kind) {
			case "livetvchannel", "tvchannel", "livetvprogram", "program":
			default:
				return false
			}
		}
	}
	return len(include) > 0 && len(splitCSV(strings.Join(include, ","))) > 0
}

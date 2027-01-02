// Package stremiolinks builds the links Stremio lists on a title's page.
package stremiolinks

import (
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// For names a title's cast, directors and studios; each opens
// Stremio's search. Stremio ignores "genres" once a meta has links, so the
// genres are repeated here with the link it would have made of them. Nil when
// there is only the genres to show.
func For(typ string, title frontend.Title) []map[string]string {
	var links []map[string]string
	add := func(category string, names []string) {
		seen := map[string]bool{}
		for _, name := range names {
			if name = strings.TrimSpace(name); name == "" || seen[name] {
				continue
			}
			if len(seen) == 10 {
				return
			}
			seen[name] = true
			links = append(links, map[string]string{"name": name, "category": category, "url": "stremio:///search?search=" + url.PathEscape(name)})
		}
	}
	people := func(people []frontend.Person) []string {
		names := make([]string, 0, len(people))
		for _, person := range people {
			names = append(names, person.Name)
		}
		return names
	}
	add("Cast", people(title.Cast))
	add("Directors", people(title.Directors))
	add("Studios", title.Studios)
	if len(links) == 0 {
		return nil
	}
	genres := make([]map[string]string, 0, len(title.Genres)+len(links))
	for _, genre := range title.Genres {
		if genre != "" {
			genres = append(genres, map[string]string{"name": genre, "category": "Genres",
				"url": "stremio:///discover/https%3A%2F%2Fv3-cinemeta.strem.io%2Fmanifest.json/" + url.PathEscape(typ) + "/top?genre=" + url.QueryEscape(genre)})
		}
	}
	return append(genres, links...)
}

// Trailers turns YouTube extras into Stremio's meta.trailers and
// meta.trailerStreams arrays. Non-YouTube extras have no ytId and are skipped.
func Trailers(extras []frontend.Extra) ([]map[string]string, []map[string]string) {
	var trailers, streams []map[string]string
	for _, extra := range extras {
		if !strings.EqualFold(extra.Source, "youtube") || extra.SourceID == "" {
			continue
		}
		kind := "Clip"
		if strings.EqualFold(extra.Kind, "trailer") || strings.EqualFold(extra.Kind, "teaser") {
			kind = "Trailer"
		}
		name := extra.Title
		if name == "" {
			name = kind
		}
		trailers = append(trailers, map[string]string{"source": extra.SourceID, "type": kind})
		streams = append(streams, map[string]string{"title": name, "ytId": extra.SourceID})
	}
	return trailers, streams
}

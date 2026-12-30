package plex

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const episodeCountShelfParam = "etherHideEpisodeCount"

func isEpisodeCountShelfLink(path, hub string) bool {
	return path == "/hubs/items" || strings.HasPrefix(path, "/hubs/items/") ||
		path == "/hubs/home/recentlyAdded" || strings.HasSuffix(path, "/continueWatching/items") ||
		strings.HasPrefix(path, "/library/sections/") && (strings.HasSuffix(path, "/recentlyAdded") || strings.HasSuffix(path, "/all")) ||
		strings.HasPrefix(path, "/library/metadata/") && hub != ""
}

func withoutRowEpisodeCounts(items []model.Metadata) []model.Metadata {
	presentation := frontend.RowPresentation{HideEpisodeCount: true}
	out := slices.Clone(items)
	for index := range out {
		item := &out[index]
		if presentation.HidesEpisodeCount(frontend.MediaType(item.Type)) {
			item.LeafCount = nil
			item.ViewedLeafCount = nil
		}
	}
	return out
}

func requiresEpisodeCounts(product string) bool {
	// Plex Web and desktop clients use leafCount for the Mark as Watched
	// action and treat a positive viewedLeafCount without a total as watched.
	switch strings.ToLower(strings.TrimSpace(product)) {
	case "plex web", "plex desktop", "plex for mac", "plex for windows", "plex for linux", "plex htpc":
		return true
	default:
		return false
	}
}

func marshalResponse(v any, pr *Request, fields, elements map[string]bool) ([]byte, error) {
	if mc, ok := v.(*model.MediaContainer); ok {
		// Web and desktop keep a zero total for Mark as Watched.
		if !requiresEpisodeCounts(pr.Product) && hasZeroTotal(mc) {
			mc = mapContainerItems(mc, withoutZeroTotal)
		}
		if pr.hideUnwatchedEpisodeCounts {
			mc = mapContainerItems(mc, posterCountItem)
		}
		v = mc
	}
	if len(fields) > 0 || len(elements) > 0 {
		return model.MarshalWithExclusions(v, pr.Format, fields, elements)
	}
	return model.Marshal(v, pr.Format)
}

// Only copy the response's item tree. Home and other cached data can also
// be read by clients that see the counts differently.
func mapContainerItems(mc *model.MediaContainer, change func(model.Metadata) model.Metadata) *model.MediaContainer {
	out := *mc
	out.Metadata = mapItems(mc.Metadata, change)
	out.Hub = mapHubItems(mc.Hub, change)
	out.SearchResult = slices.Clone(mc.SearchResult)
	for i := range out.SearchResult {
		if item := out.SearchResult[i].Metadata; item != nil {
			copy := mapItem(*item, change)
			out.SearchResult[i].Metadata = &copy
		}
	}
	return &out
}

func mapItems(items []model.Metadata, change func(model.Metadata) model.Metadata) []model.Metadata {
	out := slices.Clone(items)
	for i := range out {
		out[i] = mapItem(out[i], change)
	}
	return out
}

func mapHubItems(hubs []model.Hub, change func(model.Metadata) model.Metadata) []model.Hub {
	out := slices.Clone(hubs)
	for i := range out {
		out[i].Metadata = mapItems(out[i].Metadata, change)
	}
	return out
}

func mapItem(item model.Metadata, change func(model.Metadata) model.Metadata) model.Metadata {
	item = change(item)
	if item.Children != nil {
		children := *item.Children
		children.Metadata = mapItems(children.Metadata, change)
		item.Children = &children
	}
	if item.Related != nil {
		related := *item.Related
		related.Hub = mapHubItems(related.Hub, change)
		item.Related = &related
	}
	return item
}

// zeroTotal is a show or season whose episodes are not known (or none has
// aired). Plex for Apple TV draws 0 watched of 0 as watched.
func zeroTotal(item *model.Metadata) bool {
	return (item.Type == "show" || item.Type == "season") && item.LeafCount != nil && *item.LeafCount == 0
}

func withoutZeroTotal(item model.Metadata) model.Metadata {
	if zeroTotal(&item) {
		item.LeafCount, item.ViewedLeafCount = nil, nil
	}
	return item
}

// hasZeroTotal keeps the usual response, which has none, from being copied.
func hasZeroTotal(mc *model.MediaContainer) bool {
	var item func(*model.Metadata) bool
	items := func(list []model.Metadata) bool {
		for i := range list {
			if item(&list[i]) {
				return true
			}
		}
		return false
	}
	hubs := func(list []model.Hub) bool {
		return slices.ContainsFunc(list, func(h model.Hub) bool { return items(h.Metadata) })
	}
	item = func(m *model.Metadata) bool {
		return zeroTotal(m) || m.Children != nil && items(m.Children.Metadata) || m.Related != nil && hubs(m.Related.Hub)
	}
	return items(mc.Metadata) || hubs(mc.Hub) ||
		slices.ContainsFunc(mc.SearchResult, func(r model.SearchResult) bool { return r.Metadata != nil && item(r.Metadata) })
}

func posterCountItem(item model.Metadata) model.Metadata {
	if (item.Type == "show" || item.Type == "season") && item.LeafCount != nil {
		// As in Replex, omitting leafCount suppresses the episode badge.
		// Keep viewedLeafCount for clients that use it for partial progress.
		// Keep both real counts on fully watched items: their difference is
		// already zero, and clients can still check whether they match.
		if item.ViewedLeafCount == nil || *item.ViewedLeafCount < *item.LeafCount {
			item.LeafCount = nil
		}
	}
	return item
}

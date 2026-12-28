package plex

import (
	"context"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type unpinnedPluginsKey struct{}

// withHomePins remembers the plugin libraries that a Home request does not name
// among its pins. Pins don't narrow films and series, but leaving a plugin
// library unpinned is how an owner keeps what was watched there off a shared
// screen. A request that says nothing about pins leaves out nothing.
func (s *Server) withHomePins(ctx context.Context, pr *Request, q url.Values) context.Context {
	pins := q.Get("contentDirectoryID")
	if q.Has("pinnedContentDirectoryID") {
		pins = q.Get("pinnedContentDirectoryID")
	} else if strings.TrimSpace(pins) == "" || !homeContinueRequest(pr, q) && !splitContinueHomeScope(pr, q) {
		return ctx
	}
	pinned, _ := parseContentDirectories(pins)
	var out []int
	for _, sec := range s.userSectionsCtx(ctx, pr.User) {
		if isPluginKindSection(sec) && !slices.Contains(pinned, sec.ID) {
			out = append(out, sec.ID)
		}
	}
	if len(out) == 0 {
		return ctx
	}
	return context.WithValue(ctx, unpinnedPluginsKey{}, out)
}

func leavesOutPlugins(ctx context.Context) bool {
	out, _ := ctx.Value(unpinnedPluginsKey{}).([]int)
	return len(out) > 0
}

// followsPins reports a kept row whose titles depend on the pins of the request
// it was built for, so another request can't be answered from it.
func (s *Server) followsPins(ctx context.Context, pr *Request, hub string) bool {
	switch rowHubID(hub) {
	case "home.continue", "home.ondeck", movedContinueHubID, "continueWatching":
		return slices.ContainsFunc(s.userSectionsCtx(ctx, pr.User), isPluginKindSection)
	}
	return false
}

// withoutUnpinnedPlugins takes the titles of those libraries out of a Home row.
func (s *Server) withoutUnpinnedPlugins(ctx context.Context, items []frontend.Title) []frontend.Title {
	out, _ := ctx.Value(unpinnedPluginsKey{}).([]int)
	if len(out) == 0 || len(items) == 0 {
		return items
	}
	sections := s.sectionsForTitles(ctx, items)
	return slices.DeleteFunc(slices.Clone(items), func(item frontend.Title) bool {
		sec, ok := sections[item.Key]
		return ok && slices.Contains(out, sec.ID)
	})
}

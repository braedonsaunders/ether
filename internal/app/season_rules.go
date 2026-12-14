package app

import (
	"context"
	"strconv"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
)

// Library season rules (Libraries › Rules, "Seasons" groups such as Hide
// specials) remove a show's matching seasons and their episodes from season
// and episode lists. Season lists carry no library context, so a library's
// season rules apply to every show in that library wherever it is opened; the
// built-in TV Shows library's apply to every show.

type seasonRuleSet struct {
	id     core.LibraryID
	filter *libraryfilter.Filter
}

type seasonRuleCache struct {
	mu   sync.Mutex
	gen  uint64
	ok   bool
	sets []seasonRuleSet
}

// seasonRuleSets returns the compiled season rules of every library that has
// any, recompiled when a library changes.
func (a *App) seasonRuleSets(ctx context.Context) []seasonRuleSet {
	if a == nil || a.libraries == nil {
		return nil
	}
	c := &a.seasonRules
	gen := a.libraries.Generation()
	c.mu.Lock()
	if c.ok && c.gen == gen {
		sets := c.sets
		c.mu.Unlock()
		return sets
	}
	c.mu.Unlock()
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return nil
	}
	var sets []seasonRuleSet
	for _, lib := range libs {
		specs := libraryfilter.SeasonRuleSpecs(lib.Rules)
		if len(specs) == 0 || lib.MediaType == core.TypeMovie || lib.IsPluginBacked() {
			continue
		}
		f, err := libraryfilter.CompilePolicy(specs, "show")
		if err != nil || !f.HasSeasonRules() {
			continue
		}
		sets = append(sets, seasonRuleSet{id: lib.ID, filter: f})
	}
	c.mu.Lock()
	c.gen, c.ok, c.sets = gen, true, sets
	c.mu.Unlock()
	return sets
}

// seasonHider returns a check for one show's seasons, or nil when no library
// season rule applies to that show.
func (a *App) seasonHider(ctx context.Context, show core.RatingKey) func(number int, title string) bool {
	sets := a.seasonRuleSets(ctx)
	if len(sets) == 0 || show == 0 {
		return nil
	}
	var showTitle *core.Title
	var applies []*libraryfilter.Filter
	for _, s := range sets {
		if s.id != core.LibraryShows {
			if showTitle == nil {
				t, err := a.catalog.CachedGet(ctx, show)
				if err != nil || t == nil {
					return nil
				}
				showTitle = t
			}
			if !a.libProfiles.InLibrary(ctx, showTitle, s.id) {
				continue
			}
		}
		applies = append(applies, s.filter)
	}
	if len(applies) == 0 {
		return nil
	}
	return func(number int, title string) bool {
		for _, f := range applies {
			if f.SeasonHidden(number, title) {
				return true
			}
		}
		return false
	}
}

// withoutHiddenSeasons drops seasons, and episodes of seasons, that a library
// season rule hides. Other titles pass through.
func (a *App) withoutHiddenSeasons(ctx context.Context, items []core.Title) []core.Title {
	if len(items) == 0 || len(a.seasonRuleSets(ctx)) == 0 {
		return items
	}
	hiders := map[core.RatingKey]func(int, string) bool{}
	out := items[:0:0]
	for _, it := range items {
		var show core.RatingKey
		var number int
		var name string
		switch it.Type {
		case core.TypeSeason:
			show, number, name = it.ShowKey, it.Season, it.Title
			if show == 0 {
				show = it.ParentKey
			}
		case core.TypeEpisode:
			show, number, name = it.ShowKey, it.Season, it.SeasonTitle
		default:
			out = append(out, it)
			continue
		}
		hide, seen := hiders[show]
		if !seen {
			hide = a.seasonHider(ctx, show)
			hiders[show] = hide
		}
		if hide != nil && hide(number, defaultSeasonName(number, name)) {
			continue
		}
		out = append(out, it)
	}
	return out
}

// defaultSeasonName is the name the catalogue gives a season without its own.
func defaultSeasonName(number int, name string) string {
	if name != "" {
		return name
	}
	if number == 0 {
		return "Specials"
	}
	return "Season " + strconv.Itoa(number)
}

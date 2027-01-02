package overlays

import (
	"slices"
	"strconv"
	"strings"
)

// postersPlusSlots follows the current default2 priority. Keep unimplemented
// slots in the order so a link's numeric positions still mean the same thing.
type postersPlusSlot struct {
	name string
	fact string
}

var postersPlusSlots = []postersPlusSlot{
	{"watchlist", ""}, {"wins", factPictureWin}, {"gg_wins", factGlobeWin}, {"festival", ""},
	{"pic_noms", factNominee}, {"metacritic", factMetacritic}, {"gg_noms", factNominee},
	{"trending", factTrending}, {"trending_broad", factTrendingBroad},
	{"new_release", factRecentFilm}, {"just_added", factJustAdded}, {"new_season", factSeasonStart}, {"season_finale", factSeasonFinale},
	{"studio", factStudio}, {"director", factKnownMaker}, {"cast", factKnownCast}, {"blockbuster", ""},
	{"cult", factCult}, {"foreign", factForeign}, {"true_story", factTrueStory}, {"short_film", factShortFilm},
	{"mini_series", factMiniSeries}, {"binge_ready", factBingeReady}, {"returning", factReturning},
	{"airing", factAiring}, {"premiere", factPremiere}, {"cancelled", factCancelled}, {"ended", factEnded},
	{"physical", factPhysical}, {"streaming", factStreaming}, {"cinema", factCinema}, {"production", factProduction}, {"renewed", factRenewed},
}

func (m *postersPlusMapper) sashOrder() []string {
	var order []string
	parts := strings.FieldsFunc(m.get("sash_priority", "default2"), func(r rune) bool { return r == ',' || r == ' ' })
	if len(parts) == 0 || parts[0] == "default" || parts[0] == "default2" {
		for _, slot := range postersPlusSlots {
			order = append(order, slot.name)
		}
		if len(parts) > 0 && parts[0] == "default" {
			airing := slices.Index(order, "airing")
			order[airing], order[airing+1] = order[airing+1], order[airing]
		}
	}
	for _, part := range parts {
		if part == "default" || part == "default2" {
			continue
		}
		slot, place, moved := strings.Cut(strings.TrimPrefix(part, "-"), "@")
		order = slices.DeleteFunc(order, func(s string) bool { return s == slot })
		if strings.HasPrefix(part, "-") {
			continue
		}
		at := len(order)
		if n, err := strconv.Atoi(place); moved && err == nil {
			at = min(max(0, n), at)
		}
		order = slices.Insert(order, at, slot)
	}
	return order
}

func (m *postersPlusMapper) facts(report *postersPlusMapper, label string) []string {
	var facts, imported, skipped []string
	for _, name := range m.sashOrder() {
		i := slices.IndexFunc(postersPlusSlots, func(slot postersPlusSlot) bool { return slot.name == name })
		if i < 0 || postersPlusSlots[i].fact == "" {
			switch name {
			case "watchlist":
				name += " (Ether watchlists are per person)"
			case "festival":
				name += " (festival prizes are not stored)"
			case "blockbuster":
				name += " (box office is not stored)"
			}
			skipped = append(skipped, name)
			continue
		}
		imported = append(imported, name)
		fact := postersPlusSlots[i].fact
		if !slices.Contains(facts, fact) {
			facts = append(facts, fact)
		}
	}
	if m.flag("anime_foreign_sash", "true") && slices.Contains(facts, factForeign) {
		facts = append(facts, factAnimeForeign)
	}
	if len(imported) > 0 {
		report.row(label+" · "+strings.Join(imported, ", "), "adjusted", "data_source")
	}
	if len(skipped) > 0 {
		name := strings.Join(skipped, ", ")
		if !slices.ContainsFunc(report.out.Report, func(row overlayImport) bool { return row.Status == "skipped" && row.Name == name }) {
			report.row(name, "skipped", "no_match")
		}
	}
	return facts
}

func downgradeSashFacts(labels []string) []string {
	var facts []string
	for _, fact := range labels {
		switch fact {
		case factPictureWin, factGlobeWin:
			fact = factAward
		case factKnownMaker:
			fact = factMaker
		case factTrendingBroad:
			fact = factTrending
		case factRecentFilm, factJustAdded, factPremiere:
			fact = factRelease
		case factSeasonStart:
			fact = factNewSeason
		case factReturning:
			fact = factNewEpisode
		case factAiring, factRenewed, factEnded, factCancelled, factProduction:
			fact = factStatus
		}
		if slices.Contains(highlightFacts, fact) && !slices.Contains(facts, fact) {
			facts = append(facts, fact)
		}
	}
	return facts
}

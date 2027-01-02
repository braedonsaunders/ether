package overlays

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
)

const (
	factTrendingBroad = "trending_broad"
	factMetacritic    = "metacritic"
	factStudio        = "studio"
	factKnownCast     = "known_cast"
	factForeign       = "foreign"
	factAnimeForeign  = "anime_foreign"
	factTrueStory     = "true_story"
	factCult          = "cult"
	factShortFilm     = "short_film"
	factMiniSeries    = "mini_series"
	factBingeReady    = "binge_ready"
	factSeasonFinale  = "season_finale"
	factCinema        = "cinema"
	factStreaming     = "streaming"
	factPhysical      = "physical"
	factProduction    = "production"
	factRecentFilm    = "recent_film"
	factJustAdded     = "just_added"
	factSeasonStart   = "season_start"
	factReturning     = "returning"
	factAiring        = "airing"
	factRenewed       = "renewed"
	factPremiere      = "premiere"
	factCancelled     = "cancelled"
	factEnded         = "ended"
)

var sashFacts = []string{
	factPictureWin, factGlobeWin,
	factKnownMaker, factKnownCast,
	factTrendingBroad, factMetacritic, factStudio, factForeign,
	factAnimeForeign, factTrueStory, factCult, factShortFilm, factMiniSeries,
	factBingeReady, factSeasonFinale, factCinema, factStreaming, factPhysical,
	factProduction, factRecentFilm, factJustAdded, factSeasonStart, factReturning,
	factAiring, factRenewed, factPremiere, factCancelled, factEnded,
}

// SashEvidence is metadata for the badge's release and credit facts. It
// describes the title itself, independent of a viewer's progress.
type SashEvidence struct {
	Metacritic float64
	FirstCast  string
	Seasons    []core.SashSeason
	Home       core.SashHomeDates
}

type sashEvidenceKey struct{ service *Service }

func (s *Service) withSashEvidence(ctx context.Context, titles []core.Title, wanted bool, now time.Time) context.Context {
	if !wanted || s.o.SashEvidence == nil {
		return ctx
	}
	key := sashEvidenceKey{s}
	previous, _ := ctx.Value(key).(map[core.RatingKey]SashEvidence)
	var missing []core.Title
	for _, title := range titles {
		if _, ok := previous[title.Key]; !ok && (title.Type == core.TypeMovie || title.Type == core.TypeShow) {
			missing = append(missing, title)
		}
	}
	if len(missing) == 0 {
		return ctx
	}
	read := s.o.SashEvidence(ctx, missing, now)
	page := make(map[core.RatingKey]SashEvidence, len(previous)+len(missing))
	maps.Copy(page, previous)
	for _, title := range missing {
		page[title.Key] = read[title.Key]
	}
	return context.WithValue(ctx, key, page)
}

func needsSashEvidence(facts []string) bool {
	return slices.ContainsFunc(facts, func(f string) bool {
		switch f {
		case factMetacritic, factKnownCast, factMiniSeries, factBingeReady, factSeasonFinale,
			factCinema, factStreaming, factPhysical, factRecentFilm, factJustAdded,
			factSeasonStart, factReturning, factAiring, factRenewed:
			return true
		}
		return false
	})
}

func needsFilmReleaseEvidence(facts []string) bool {
	return slices.Contains(facts, factCinema) || slices.Contains(facts, factProduction)
}

const sashFortnight = 14 * 24 * time.Hour

func airedWithin(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now) && now.Sub(at) <= sashFortnight
}

func nearAirDate(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now.Add(sashFortnight)) && !at.Before(now.Add(-sashFortnight))
}

func knownDatePassed(at, now time.Time) bool {
	return !at.IsZero() && !at.After(now)
}

func completeSashSeason(s core.SashSeason) bool {
	return s.Expected > 0 && s.Episodes == s.Expected && s.FirstNumber == 1 &&
		s.LastNumber == s.Expected && s.Aired == s.Expected && !s.LastAired.IsZero()
}

// Ether's selection is limited to distinctive production labels. A major
// studio credit would otherwise hide the title's other facts on most films.
var sashStudios = []string{
	"Studio Ghibli", "Pixar", "Lucasfilm", "Walt Disney Animation Studios",
	"Aardman", "Laika", "Cartoon Saloon", "DreamWorks Animation", "Illumination",
	"Sony Pictures Animation", "Blue Sky Studios", "Toei Animation", "Production I.G",
	"Kyoto Animation", "Science SARU", "MAPPA", "Madhouse", "ufotable", "WIT STUDIO",
	"A24", "NEON", "Blumhouse Productions", "Hammer Film Productions",
	"Amblin Entertainment", "Working Title Films", "The Jim Henson Company", "Troma Entertainment",
}

func sashStudio(studios []string) string {
	for _, studio := range sashStudios {
		if slices.ContainsFunc(studios, func(s string) bool { return strings.EqualFold(studio, strings.TrimSpace(s)) }) {
			return studio
		}
	}
	return ""
}

func sashFactText(fact string, t *core.Title, f Facts, now time.Time, say func(extend.Text) string) string {
	movie, show := t.Type == core.TypeMovie, t.Type == core.TypeShow
	e := f.sash
	status := strings.ToLower(strings.TrimSpace(t.Status))
	ended := status == "ended"
	cancelled := status == "canceled" || status == "cancelled"
	switch fact {
	case factMetacritic:
		if e.Metacritic >= 81 {
			return say(extend.T("Critics’ Pick"))
		}
	case factStudio:
		return sashStudio(t.Studios)
	case factKnownCast:
		if _, known := sashActors[core.FoldSearchText(e.FirstCast)]; known {
			return shortName(e.FirstCast)
		}
	case factForeign, factAnimeForeign:
		lang := strings.ToLower(strings.TrimSpace(t.Language))
		anime := t.IsAnime()
		if (movie || show) && lang != "" && lang != "en" && lang != "und" && lang != "xx" && anime == (fact == factAnimeForeign) {
			return say(extend.T("Foreign Language"))
		}
	case factTrueStory:
		if slices.Contains(t.Keywords, "based on true story") {
			return say(extend.T("True Story"))
		}
	case factCult:
		if movie && (slices.Contains(t.Keywords, "cult classic") || slices.Contains(t.Keywords, "cult film")) {
			return say(extend.T("Cult Classic"))
		}
	case factShortFilm:
		if movie && t.Runtime > 0 && t.Runtime <= 40*time.Minute {
			return say(extend.T("Short Film"))
		}
	case factMiniSeries:
		if show && len(e.Seasons) == 1 && e.Seasons[0].Number == 1 &&
			(slices.Contains(t.Keywords, "miniseries") || slices.Contains(t.Keywords, "limited series")) {
			return say(extend.T("Miniseries"))
		}
	case factBingeReady:
		if show && ended && len(e.Seasons) > 0 {
			for i, season := range e.Seasons {
				if season.Number != i+1 || !completeSashSeason(season) {
					return ""
				}
			}
			return say(extend.T("Binge Ready"))
		}
	case factSeasonFinale:
		if show && len(e.Seasons) > 0 {
			last := e.Seasons[len(e.Seasons)-1]
			if completeSashSeason(last) && airedWithin(last.LastAired, now) {
				return say(extend.T("Season Finale"))
			}
		}
	case factSeasonStart:
		if show && slices.ContainsFunc(e.Seasons, func(s core.SashSeason) bool {
			return s.Number >= 2 && nearAirDate(s.Premiere, now)
		}) {
			return say(extend.T("New Season"))
		}
	case factReturning:
		if show && !ended && !cancelled && slices.ContainsFunc(e.Seasons, func(s core.SashSeason) bool {
			return nearAirDate(s.LastNonPremiere, now) || nearAirDate(s.NextNonPremiere, now)
		}) {
			return say(extend.T("Returning"))
		}
	case factAiring:
		if show && !ended && !cancelled && (airedWithin(t.LastAirDate, now) ||
			slices.ContainsFunc(e.Seasons, func(s core.SashSeason) bool {
				return nearAirDate(s.LastAired, now) || nearAirDate(s.Next, now)
			})) {
			return say(extend.T("Airing"))
		}
	case factRenewed:
		if show && status == "returning series" {
			var latestAired int
			for _, s := range e.Seasons {
				if knownDatePassed(s.Premiere, now) || !s.LastAired.IsZero() {
					latestAired = max(latestAired, s.Number)
				}
			}
			if latestAired > 0 && e.Seasons[len(e.Seasons)-1].Number > latestAired {
				return say(extend.T("Renewed"))
			}
		}
	case factPremiere:
		if show && airedWithin(t.Released, now) {
			return say(extend.T("Premiere"))
		}
	case factCancelled:
		if show && cancelled {
			return say(extend.T("Canceled"))
		}
	case factEnded:
		if show && ended {
			return say(extend.T("Ended"))
		}
	case factRecentFilm:
		if movie && (airedWithin(t.CinemaReleased, now) || airedWithin(t.HomeVideoReleased, now)) &&
			!airedWithin(e.Home.Digital, now) && !airedWithin(e.Home.TV, now) {
			return say(extend.T("New Release"))
		}
	case factJustAdded:
		if movie && (airedWithin(e.Home.Digital, now) || airedWithin(e.Home.TV, now)) {
			return say(extend.T("Just Added"))
		}
	case factCinema:
		if movie && knownDatePassed(t.CinemaReleased, now) && !f.release.playable &&
			!knownDatePassed(t.HomeReleased, now) && !knownDatePassed(t.HomeVideoReleased, now) &&
			!knownDatePassed(e.Home.Digital, now) && !knownDatePassed(e.Home.Physical, now) && !knownDatePassed(e.Home.TV, now) &&
			(f.release.awaiting || t.HomeReleaseChecked && t.HomeReleased.After(now) || airedWithin(t.CinemaReleased, now)) {
			return say(extend.T("In Cinemas"))
		}
	case factStreaming:
		if movie && knownDatePassed(e.Home.Digital, now) {
			return say(extend.T("Streaming"))
		}
	case factPhysical:
		if movie && knownDatePassed(e.Home.Physical, now) {
			return say(extend.T("On Disc"))
		}
	case factProduction:
		if (movie || show) && (status == "in production" || status == "post production" || status == "planned") &&
			!f.release.playable && !knownDatePassed(t.Released, now) && !knownDatePassed(t.CinemaReleased, now) &&
			!knownDatePassed(t.HomeReleased, now) && !knownDatePassed(t.FirstPublicScreening, now) {
			return say(extend.T("In production"))
		}
	}
	return ""
}

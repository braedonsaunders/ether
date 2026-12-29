package overlays

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Highlight is what is worth a badge about a title beyond its own row.
type Highlight struct {
	TrendRank int    // place in today's chart, 0 outside of it
	Maker     string // a film's director, a show's creator
	Award     string // one of the ratings package's awards
}

// The facts a badge can pick from.
const (
	factAward      = "award"
	factPictureWin = "picture_win"
	factGlobeWin   = "globe_win"
	factNominee    = "nominee"
	factTrending   = "trending"
	factNewSeason  = "new_season"
	factNewEpisode = "new_episode"
	factRelease    = "new_release"
	factLeaving    = "leaving"
	factMaker      = "maker"
	factKnownMaker = "known_maker"
	factNetwork    = "network"
	factStatus     = "status"
)

// highlightFacts is the default order in Ether's own designs.
var highlightFacts = []string{factAward, factNominee, factTrending, factRelease, factNewSeason, factNewEpisode, factLeaving, factMaker, factNetwork, factStatus}

func validHighlightFacts(facts []string) bool {
	return len(facts) <= len(highlightFacts) && !slices.ContainsFunc(facts, func(f string) bool { return !slices.Contains(highlightFacts, f) })
}

func validHighlightLabels(facts []string) bool {
	return len(facts) <= len(highlightFacts)+len(sashFacts) && !slices.ContainsFunc(facts, func(f string) bool {
		return !slices.Contains(highlightFacts, f) && !slices.Contains(sashFacts, f)
	})
}

// badgeFacts is the order in which the badge picks its fact. It is empty for a
// design whose ribbon has one trigger.
func (v Settings) badgeFacts() []string {
	if !v.Status || v.RibbonTrigger != "" && v.RibbonTrigger != RibbonTriggerAutomatic {
		return nil
	}
	if v.usesLandscapeLook() {
		if look := v.Canvas.LandscapeLook; len(look.BadgeLabels) > 0 {
			return look.BadgeLabels
		} else if len(look.BadgeFacts) > 0 {
			return look.BadgeFacts
		}
	}
	if v.Layers == nil {
		return nil
	}
	if len(v.Layers.Labels) > 0 {
		return v.Layers.Labels
	}
	return v.Layers.Facts
}

func (v Settings) wantsHighlights() bool {
	facts := v.badgeFacts()
	return slices.ContainsFunc(facts, func(f string) bool {
		return awardFact(f) || f == factTrending || f == factTrendingBroad || f == factMaker || f == factKnownMaker
	})
}

func awardFact(fact string) bool {
	return fact == factAward || fact == factNominee || fact == factPictureWin || fact == factGlobeWin
}

func (v Settings) wantsAwards() bool {
	if v.RibbonShape == RibbonShapeOff || v.Canvas != nil && v.Canvas.isHidden("ribbon") {
		return false
	}
	return slices.ContainsFunc(v.badgeFacts(), awardFact)
}

type highlightsKey struct{ service *Service }

// withHighlights reads the highlights of a page of titles at once.
func (s *Service) withHighlights(ctx context.Context, cfg Settings, titles []core.Title) context.Context {
	if s.o.Highlights == nil || !cfg.Enabled || !cfg.wantsHighlights() && !cfg.forLandscape().wantsHighlights() {
		return ctx
	}
	prev, _ := ctx.Value(highlightsKey{s}).(map[core.RatingKey]Highlight)
	var missing []core.Title
	for _, t := range titles {
		if _, ok := prev[t.Key]; !ok && (t.Type == core.TypeMovie || t.Type == core.TypeShow) {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 {
		return ctx
	}
	read := s.o.Highlights(ctx, missing)
	page := make(map[core.RatingKey]Highlight, len(prev)+len(missing))
	maps.Copy(page, prev)
	for _, t := range missing {
		page[t.Key] = read[t.Key]
	}
	return context.WithValue(ctx, highlightsKey{s}, page)
}

func (s *Service) highlight(ctx context.Context, cfg Settings, t *core.Title) Highlight {
	if !cfg.wantsHighlights() {
		return Highlight{}
	}
	page, _ := s.withHighlights(ctx, cfg, []core.Title{*t}).Value(highlightsKey{s}).(map[core.RatingKey]Highlight)
	return page[t.Key]
}

// highlight is the first of the facts that is true of the title, and its text.
func highlight(facts []string, t *core.Title, f Facts, now time.Time, lang string) (fact, label string) {
	for _, fact := range facts {
		if label := factLabel(fact, t, f, now, lang); label != "" {
			return fact, label
		}
	}
	return "", ""
}

func factLabel(fact string, t *core.Title, f Facts, now time.Time, lang string) string {
	say := func(text extend.Text) string {
		return rowtext.Template(text.Source).Render(rowtext.Locale(lang), text.Source)
	}
	switch fact {
	case factAward:
		switch f.Highlight.Award {
		case "oscar_winner":
			return say(extend.T("Oscar Winner"))
		case "emmy_winner":
			return say(extend.T("Emmy Winner"))
		case "globe_winner":
			return say(extend.T("Globe Winner"))
		}
	case factPictureWin:
		if t.Type == core.TypeMovie {
			year := t.Year
			if year == 0 {
				year = t.Released.Year()
			}
			if listedBestPicture(t.IDs) || year >= bestPictureFirstUnlistedFilmYear && f.Highlight.Award == "oscar_winner" {
				return say(extend.T("Oscar Winner"))
			}
		}
		if t.Type == core.TypeShow && f.Highlight.Award == "emmy_winner" {
			return say(extend.T("Emmy Winner"))
		}
	case factGlobeWin:
		if (t.Type == core.TypeMovie || t.Type == core.TypeShow) && f.Highlight.Award == "globe_winner" {
			return say(extend.T("Globe Winner"))
		}
	case factNominee:
		switch f.Highlight.Award {
		case "oscar_nominee":
			return say(extend.T("Oscar Nominee"))
		case "emmy_nominee":
			return say(extend.T("Emmy Nominee"))
		case "globe_nominee":
			return say(extend.T("Globe Nominee"))
		}
	case factTrending, factTrendingBroad:
		if rank := f.Highlight.TrendRank; fact == factTrending && rank > 0 && rank <= 40 || fact == factTrendingBroad && rank > 40 && rank <= 100 {
			return rowtext.Template(extend.T("#{rank} Today").Source, "rank", strconv.Itoa(rank)).
				Render(rowtext.Locale(lang), fmt.Sprintf("#%d Today", rank))
		}
	case factNewSeason:
		if f.NewSeason {
			return say(extend.T("New Season"))
		}
	case factNewEpisode:
		if f.NewEpisode {
			return say(extend.T("New Episode"))
		}
	case factRelease:
		if newlyReleased(t, now) {
			return say(extend.T("New Release"))
		}
	case factLeaving:
		if f.LastChance.After(now) {
			return formatLeavingDate(f.LastChance, lang)
		}
	case factMaker:
		return shortName(f.Highlight.Maker)
	case factKnownMaker:
		if _, known := sashMakers[core.FoldSearchText(f.Highlight.Maker)]; known {
			return shortName(f.Highlight.Maker)
		}
	case factNetwork:
		if t.Type == core.TypeShow && t.PosterBrand != nil {
			return sanitizeLabel(t.PosterBrand.Name)
		}
	case factStatus:
		label, _ := showRibbonStatus(t, lang)
		return label
	default:
		return sashFactText(fact, t, f, now, say)
	}
	return ""
}

// newlyReleased reports a film or show that came out within the last 30 days.
func newlyReleased(t *core.Title, now time.Time) bool {
	return (t.Type == core.TypeMovie || t.Type == core.TypeShow) && !t.Released.IsZero() && !t.Released.After(now) && now.Sub(t.Released) < 30*24*time.Hour
}

// shortName fits a person's name to a badge: "Denis Villeneuve" is
// "D. Villeneuve", "Guillermo del Toro" is "G. del Toro". A name that is short
// or not in our letters stays whole.
func shortName(name string) string {
	name = sanitizeLabel(name)
	words := strings.Fields(name)
	if len(words) < 2 || utf8.RuneCountInString(name) <= 12 || strings.IndexFunc(name, func(r rune) bool { return r >= 0x250 }) >= 0 {
		return name
	}
	from := len(words) - 1
	if last := strings.ToLower(strings.TrimSuffix(words[from], ".")); from > 1 && slices.Contains([]string{"jr", "sr", "ii", "iii"}, last) {
		from--
	}
	for from > 1 && words[from-1] == strings.ToLower(words[from-1]) {
		from--
	}
	first, _ := utf8.DecodeRuneInString(words[0])
	return string(first) + ". " + strings.Join(words[from:], " ")
}

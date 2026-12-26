package releasepolicy

import (
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	// shortFilm is the length below which a film is hardly ever posted.
	shortFilm = 40 * time.Minute
	// farMorePopular is how many times as popular a film has to be to get the
	// copies of its name when nothing else tells them apart.
	farMorePopular = 4
	// justOut is how soon after its release most copies of a film are posted, and
	// longOut when hardly any are any more.
	justOut = 90 * 24 * time.Hour
	longOut = 180 * 24 * time.Hour
)

// belongsTo reports that a copy whose name fits t is t's rather than one of the
// other films'.
func belongsTo(t *core.Title, others []core.Title, c FilmCopy, now time.Time) bool {
	if len(others) == 0 || c.Release.OwnerMatch {
		return true
	}
	if matched, _ := releaseparse.CompareTitleIDs(c.Release.ReportedTitleIDs(), t.IDs); matched {
		return true
	}
	info := c.Release.Info
	if info.Title == "" {
		info = releaseparse.Parse(c.Release.Name)
	}
	for i := range others {
		o := &others[i]
		if o.Key == t.Key || !fitsFilm(o, c.Release, info) {
			continue
		}
		if !likelier(t, o, info, c, now) {
			return false
		}
	}
	return true
}

// likelier compares two films whose names both fit a copy. The first thing that
// tells them apart decides; when nothing does, the copy is neither's.
func likelier(t, o *core.Title, info core.ReleaseInfo, c FilmCopy, now time.Time) bool {
	if a, b := sameWords(info.Title, t), sameWords(info.Title, o); a != b {
		return a
	}
	named := func(t *core.Title) bool { return info.Year == t.Year || info.Year == firstDay(t).Year() }
	if a, b := named(t), named(o); info.Year > 0 && a != b {
		return a
	}
	// Nobody has a copy more than a day before anybody could see the film.
	possible := func(t *core.Title) bool {
		first := firstDay(t)
		return c.Posted.IsZero() || first.IsZero() || !c.Posted.Before(first.Add(-moviePublicationGrace))
	}
	if a, b := possible(t), possible(o); a != b {
		return a
	}
	if m := c.Media; m != nil && !m.Estimated && !m.DurationEstimated && m.Duration > 0 && t.Runtime > 0 && o.Runtime > 0 {
		fits := func(length time.Duration) bool {
			return (length - m.Duration).Abs() <= max(4*time.Minute, length/20)
		}
		if a, b := fits(t.Runtime), fits(o.Runtime); a != b {
			return a
		}
	}
	short := func(t *core.Title) bool { return t.Runtime > 0 && t.Runtime < shortFilm }
	if a, b := short(t), short(o); a != b && t.Runtime > 0 && o.Runtime > 0 {
		return b
	}
	out := func(t *core.Title) bool {
		p := MoviePublicationFor(t, now)
		return p.OutAtHome && (c.Posted.IsZero() || !c.Posted.Before(p.HomeCutoff))
	}
	if a, b := out(t), out(o); a != b {
		return a
	}
	if !c.Posted.IsZero() {
		age := func(t *core.Title) time.Duration {
			p := MoviePublicationFor(t, now)
			if p.HomeCutoff.IsZero() {
				return c.Posted.Sub(p.Start)
			}
			return c.Posted.Sub(p.HomeCutoff)
		}
		if a, b := age(t), age(o); a >= 0 && a <= justOut && b > longOut {
			return true
		} else if b >= 0 && b <= justOut && a > longOut {
			return false
		}
	}
	return t.Popularity > farMorePopular*max(o.Popularity, 0.1)
}

// sameWords compares a copy's title with a film's titles word by word, with their
// articles. A server in another language keeps the English one beside its own.
func sameWords(title string, t *core.Title) bool {
	words := strings.Join(releaseparse.Tokens(title), " ")
	for _, name := range []string{t.Title, t.OriginalTitle, t.EnglishTitle} {
		if name != "" && strings.Join(releaseparse.Tokens(name), " ") == words {
			return true
		}
	}
	return false
}

// firstDay is the first day known on which somebody could see the film.
func firstDay(t *core.Title) (first time.Time) {
	for _, day := range []time.Time{t.FirstPublicScreening, t.CinemaReleased, t.Released, t.HomeVideoReleased, t.HomeReleased} {
		if day = firstDate(t, day); !day.IsZero() && (first.IsZero() || day.Before(first)) {
			first = day
		}
	}
	return first
}

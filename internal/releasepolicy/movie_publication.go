package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	PostedBeforeScreening   = "Posted before the film was shown anywhere"
	PostedBeforeHomeRelease = "Posted before the film was released for home viewing. This copy is likely fake."

	// SharedFilmName refuses a copy that fits another film of this name as well.
	SharedFilmName = "identity ambiguous: " + SharedName

	moviePublicationGrace = 24 * time.Hour
	// homeReleaseGrace is how long before its first known home date a film's
	// genuine copies appear. The earliest country is not always listed.
	homeReleaseGrace   = 7 * 24 * time.Hour
	recentCinemaWindow = 30 * 24 * time.Hour
	// homeSettled is how long after its home date the film's copies are real
	// whenever they were posted: TMDB often misses the first country.
	homeSettled = 90 * 24 * time.Hour
	// lateSettled is when a film has real copies among those posted after its first
	// weeks in cinemas. Until then one alone is doubted. A home date that is still
	// ahead changes nothing: it is often only that of one country.
	lateSettled = 60 * 24 * time.Hour
)

// MoviePublication captures what a film's dates say about its copies.
type MoviePublication struct {
	ScreeningCutoff time.Time
	// Start is when the film came to cinemas, or its only date.
	Start time.Time
	// HomeCutoff is when genuine copies can appear by the film's home dates.
	HomeCutoff time.Time
	// DoubtEnds is when a copy with the right name counts whatever its time.
	DoubtEnds time.Time
	// OutAtHome tells that HomeCutoff has passed.
	OutAtHome bool
	// DoubtOver tells that DoubtEnds has passed.
	DoubtOver bool
	// NeverInCinemas tells that TMDB was asked and knows neither a cinema release
	// nor a premiere. That can also mean that nobody has entered one.
	NeverInCinemas bool
	// OnlyAtHome tells that it knows a home or TV date or a provider instead.
	// Nobody films such a film from a screen.
	OnlyAtHome bool
	// LateSettled tells that the film started long ago.
	LateSettled bool
	// FirstYear tells that the film came home, or without a home date was first
	// shown, within the last year.
	FirstYear bool
	// DatesUnknown marks a recent film whose release dates have not been
	// read yet. They should be read before its copies are judged.
	DatesUnknown bool
	// DatesIncomplete marks a film that has been in cinemas on a day that isn't stored:
	// versions up to 0.4.1 kept only its home dates. TMDB should be asked before its
	// copies are judged, and before anything is taken away for them.
	DatesIncomplete bool
}

// AskFirst tells that a film's copies shouldn't be judged by its stored dates alone.
func (p MoviePublication) AskFirst() bool { return p.DatesUnknown || p.DatesIncomplete }

// MoviePublicationFor reads the film's dates. TMDB lists home dates for few
// countries and often late: they let copies count, and are never enough to call
// one a fake.
func MoviePublicationFor(t *core.Title, now time.Time) MoviePublication {
	var policy MoviePublication
	if t.Type != core.TypeMovie {
		return policy
	}
	released, screening, home := firstDate(t, t.Released), firstDate(t, t.FirstPublicScreening), firstDate(t, t.HomeVideoReleased)
	if tv := firstDate(t, t.HomeReleased); home.IsZero() || !tv.IsZero() && tv.Before(home) {
		home = tv // shown on TV
	}
	// A premiere or a limited run can be weeks before the film comes to cinemas
	// everywhere, and Released months after it.
	start := firstDate(t, t.CinemaReleased)
	if start.IsZero() {
		if start = released; screening.After(start) {
			start = screening
		}
	}
	policy.Start = start
	policy.NeverInCinemas = t.HomeReleaseChecked && t.NoCinemaRelease
	// More than a year after it a home date is a new edition's, and says
	// nothing about when the film first came home.
	if !home.IsZero() && (start.IsZero() || !home.After(start.AddDate(1, 0, 0))) {
		policy.HomeCutoff = home.Add(-homeReleaseGrace)
	}
	if !t.HomeListedAt.IsZero() {
		// Ether may have asked for the first time long after the film was there.
		// The first weeks in cinemas count only if it was listed in them.
		listed := t.HomeListedAt.Add(-moviePublicationGrace)
		if !t.HomeListedAt.Before(start.Add(DefaultFilmRule.Early)) {
			listed = start.Add(DefaultFilmRule.Early)
		} else if start.Before(listed) {
			listed = start
		}
		if policy.HomeCutoff.IsZero() || listed.Before(policy.HomeCutoff) {
			policy.HomeCutoff, home = listed, t.HomeListedAt
		}
	}
	// Nobody has the film more than a day before it was first shown, in cinemas, on
	// TV or by a provider, or a week before its home release.
	if !screening.IsZero() {
		policy.ScreeningCutoff = screening.Add(-moviePublicationGrace)
		if !policy.HomeCutoff.IsZero() && policy.HomeCutoff.Before(policy.ScreeningCutoff) {
			policy.ScreeningCutoff = policy.HomeCutoff
		}
	}
	policy.OnlyAtHome = policy.NeverInCinemas && !policy.HomeCutoff.IsZero()
	switch {
	case !policy.HomeCutoff.IsZero():
		policy.DoubtEnds = home.Add(homeSettled)
		if year := start.AddDate(1, 0, 0); !start.IsZero() && year.Before(policy.DoubtEnds) {
			policy.DoubtEnds = year
		}
		policy.OutAtHome = !now.Before(policy.HomeCutoff)
	case !start.IsZero():
		policy.DoubtEnds = start.AddDate(1, 0, 0)
		policy.DatesUnknown = !t.HomeReleaseChecked && now.Before(start.Add(recentCinemaWindow))
	}
	policy.LateSettled = !start.IsZero() && !now.Before(start.Add(lateSettled))
	first := firstHomeDay(t)
	if first.IsZero() {
		first = firstDay(t)
	}
	policy.FirstYear = !first.IsZero() && now.Before(first.AddDate(1, 0, 0))
	policy.DoubtOver = policy.DoubtEnds.IsZero() || !now.Before(policy.DoubtEnds)
	policy.DatesIncomplete = !policy.DoubtOver && t.HomeReleaseChecked && !t.NoCinemaRelease && t.CinemaReleased.IsZero() && t.FirstPublicScreening.IsZero()
	return policy
}

// firstDate drops a date more than two years after the film's year. It is a new
// edition's or a return to cinemas: the film itself came out before.
func firstDate(t *core.Title, date time.Time) time.Time {
	if t.Year > 0 && date.Year() > t.Year+2 {
		return time.Time{}
	}
	return date
}

func IsHomeVideoSource(source core.Source) bool {
	switch source {
	case core.SourceDVD, core.SourceBluRay, core.SourceRemux, core.SourceWEBDL, core.SourceWEBRip, core.SourceHDTV:
		return true
	default:
		return false
	}
}

// PostedAt is when a copy was posted, or zero.
func PostedAt(r core.Release) time.Time {
	if !r.UsenetDate.IsZero() && (r.PubDate.IsZero() || r.UsenetDate.Before(r.PubDate)) {
		return r.UsenetDate
	}
	return r.PubDate
}

// NamesHomeSource reports a copy that says it was made from a home release.
func NamesHomeSource(r core.Release) bool {
	source := r.Info.Source
	if source == core.SourceUnknown {
		source = releaseparse.Parse(r.Name).Source
	}
	return IsHomeVideoSource(source)
}

// DoubtedReason reports a refusal that another copy, a date or a look can take back.
func DoubtedReason(reason string) bool {
	return reason == PostedBeforeHomeRelease || reason == SharedFilmName || reason == PostedBeforeBroadcast
}

// firstHomeDay is the first day on which TMDB lists the film at home. A date more than
// three years after the film's year is a new edition's.
func firstHomeDay(t *core.Title) (first time.Time) {
	for _, day := range []time.Time{t.HomeVideoReleased, t.HomeReleased} {
		if !day.IsZero() && (t.Year == 0 || day.Year() <= t.Year+3) && (first.IsZero() || day.Before(first)) {
			first = day
		}
	}
	return first
}

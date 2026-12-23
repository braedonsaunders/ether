package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	PostedBeforeScreening   = "Posted before the film was shown anywhere"
	PostedBeforeHomeRelease = "Posted before the film was released for home viewing. This copy is likely fake."

	moviePublicationGrace = 24 * time.Hour
	recentCinemaWindow    = 30 * 24 * time.Hour
)

// MoviePublication captures the date rules for evaluating copies of a film.
type MoviePublication struct {
	ScreeningCutoff    time.Time
	HomeCutoff         time.Time
	AwaitingHomeDate   bool
	HomeReleasePending bool
}

func MoviePublicationFor(t *core.Title, now time.Time) MoviePublication {
	var policy MoviePublication
	if t.Type != core.TypeMovie {
		return policy
	}
	if !t.FirstPublicScreening.IsZero() {
		policy.ScreeningCutoff = t.FirstPublicScreening.Add(-moviePublicationGrace)
	}
	// Released normally holds the theatrical date. A premiere can be
	// the only known screening, or precede a much later cinema release.
	cinema := t.Released
	if t.FirstPublicScreening.After(cinema) {
		cinema = t.FirstPublicScreening
	}
	// More than a year after it a home date is a new edition's, and says
	// nothing about when the film first came home.
	first := cinema.IsZero() || !t.HomeVideoReleased.After(cinema.AddDate(1, 0, 0))
	if !t.HomeVideoReleased.IsZero() && first {
		policy.HomeCutoff = t.HomeVideoReleased.Add(-moviePublicationGrace)
		policy.HomeReleasePending = now.Before(policy.HomeCutoff)
	} else {
		policy.AwaitingHomeDate = !cinema.IsZero() && !cinema.Before(now.Add(-recentCinemaWindow))
	}
	return policy
}

func IsHomeVideoSource(source core.Source) bool {
	switch source {
	case core.SourceDVD, core.SourceBluRay, core.SourceRemux, core.SourceWEBDL, core.SourceWEBRip, core.SourceHDTV:
		return true
	default:
		return false
	}
}

func (p MoviePublication) Reject(r core.Release) string {
	// Native local releases use their modification time as PubDate.
	if p == (MoviePublication{}) || r.GrantedLocalFile() {
		return ""
	}
	if p.AwaitingHomeDate || !p.HomeCutoff.IsZero() {
		source := r.Info.Source
		if source == core.SourceUnknown {
			source = releaseparse.Parse(r.Name).Source
		}
		if IsHomeVideoSource(source) {
			if p.AwaitingHomeDate || (r.PubDate.IsZero() && p.HomeReleasePending) ||
				(!r.PubDate.IsZero() && r.PubDate.Before(p.HomeCutoff)) {
				return PostedBeforeHomeRelease
			}
			if !p.HomeCutoff.IsZero() {
				return ""
			}
		}
	}
	if !p.ScreeningCutoff.IsZero() && !r.PubDate.IsZero() && r.PubDate.Before(p.ScreeningCutoff) {
		return PostedBeforeScreening
	}
	return ""
}

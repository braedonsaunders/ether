package match

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// earlyDays is how long before its known home release date a film's home
// release from a feed is believed.
const earlyDays = 14

// HomeRules is what SearchFrom takes into account besides a film's dates.
type HomeRules struct {
	Mode       string // the availability mode for films (config.Availability.ModeFor)
	OffsetDays int    // the owner's, on a known home release date
	Seen       bool   // a source has listed a home release (availability.Service.HomeReleaseSeen)
	Pinned     bool   // a strict pin chooses the release: there is nothing to search for
}

// Film says how far a film is from its home release.
type Film struct {
	Out    bool // in cinemas or later
	Home   bool // out at home, by its dates
	Search bool // Keep looks for it by itself
	// From is when it does if not now, Date the known home release date.
	// Without a Date, From is where Ether stops waiting for one.
	From, Date time.Time
	// believed: a home release posted since is taken though none should exist yet.
	believed bool
	since    time.Time
}

// SearchFrom is the one rule for when Keep looks for a film by itself: once it
// is out at home, as the catalogue's digital mode judges that, or a source has
// listed it so. A film without a date is searched, and so is one more than a
// year after its cinema date, whose only known home date can be a new edition's.
// Anything but a film goes by its air date.
func SearchFrom(t *core.Title, r HomeRules, now time.Time) Film {
	if t.IsFutureRelease(now) {
		return Film{From: t.Released}
	}
	f := Film{Out: true, Home: true, Search: true}
	if t.Type != core.TypeMovie || t.ManualType != "" || t.Key.Kind() == core.KindLocal {
		return f
	}
	var home time.Time
	if t.HomeReleaseChecked {
		home = t.HomeReleased
	}
	if !t.Released.IsZero() && t.Released.Before(now.AddDate(-1, 0, 0)) {
		f.believed = true
		if !home.IsZero() && !home.After(t.Released.AddDate(1, 0, 0)) {
			f.since = home.AddDate(0, 0, -earlyDays) // its first home release
		}
		return f
	}
	from, dated := catalog.MovieHomeReleaseFrom(t, home, r.OffsetDays)
	if from.IsZero() {
		return f
	}
	f.Home = catalog.MovieHomeReleaseAdmitted(t, home, now, 0)
	if dated {
		f.since = home.AddDate(0, 0, -earlyDays)
		f.believed = !now.Before(f.since)
	}
	if catalog.MovieHomeReleaseAdmitted(t, home, now, r.OffsetDays) {
		return f
	}
	f.Search, f.From = r.Seen || r.Pinned || r.Mode == config.ModeImmediate, from
	if dated {
		f.Date = home
	}
	return f
}

// Taking is what Film.Takes says of a release.
type Taking uint8

const (
	TakeNever  Taking = iota
	TakeRanked        // if the ranking takes it, its rules for fakes among them
	TakeEarly         // also if those say it was posted before the home release
)

// Takes says whether Keep may take r for the film by itself now, however r was
// found: nothing before the cinema date, and no copy made before the home
// release until that has come, whatever the profile allows. A home release is
// believed from earlyDays before a known date, unless it was posted before that.
func (f Film) Takes(r core.Release) Taking {
	named := releaseparse.Parse(r.Name).Source
	switch {
	case !f.Out, !f.Home && (preRelease(r.Info.Source) || preRelease(named)):
		return TakeNever
	case f.believed && (r.PubDate.IsZero() || !r.PubDate.Before(f.since)) && !preRelease(r.Info.Source) && releasepolicy.IsHomeVideoSource(named):
		return TakeEarly
	}
	return TakeRanked
}

func preRelease(s core.Source) bool { return s == core.SourceCam || s == core.SourceScreener }

// grabs are the rows that Keep may add by itself.
func (f Film) grabs(rows []core.Release) []core.Release {
	return slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return f.Takes(r) == TakeNever })
}

func (p *pass) film(ctx context.Context, t *core.Title, now time.Time) (Film, error) {
	if p.Home == nil || t.Type != core.TypeMovie {
		return Film{Out: true, Home: true, Search: true}, nil
	}
	rules, err := p.Home(ctx, t)
	return SearchFrom(t, rules, now), err
}

// pressed reports whether a person asked for this look: a Search, Try again, or
// a pick that was cleared. That lasts until a look has had its answer; what
// follows starts by itself. A Keep press asks for no search.
func pressed(j keep.Job) bool {
	if j.Kind != keep.JobRetry {
		return false
	}
	switch j.Outcome {
	case keep.JobUnreleased, keep.JobNoRelease, keep.JobAddsOff, keep.JobExhausted:
		return false
	}
	return j.Reason != keep.ReasonAwaitingAdd && j.Reason != keep.ReasonUnverified
}

// stored looks for a copy of a film that is not searched for yet in what Ether
// has already, and asks no indexer. Without one, waits is what becomes of the
// job: it follows a download on an account, or waits for the film.
func (p *pass) stored(ctx context.Context, t *core.Title, profile string, prior Resume, film Film, now time.Time) (d decision, waits runner.Result, found bool) {
	waits = runner.Result{Verdict: runner.Unreleased, ReleaseDate: film.From}
	if p.Stored == nil {
		return decision{}, waits, false
	}
	search := p.Search
	p.Search = p.Stored
	d = p.match(ctx, t, profile, prior, false, now)
	p.Search = search
	d.result.Search = nil // nobody was asked
	d.uncached = true
	switch {
	case ctx.Err() != nil:
		return d, runner.Result{Err: ctx.Err()}, false
	case len(d.routes) > 0:
		return d, waits, true
	case d.result.Err == nil && (d.result.Verdict == runner.AwaitingAdd || d.result.Verdict == runner.Unverified):
		return d, waits, false
	}
	return d, d.result, false
}

package match

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// A title that is kept in several versions is searched for once in a round. The version
// that comes first asks the sources of all that are to be searched for then, and the jobs of
// the others run right after its own (runner.Result.Versions): each has its own share of
// the answer, and goes by its own rules, sources and waits, as if it had asked
// (resolver.Service.ReviewVersionForKeep). Nothing is written down for another version.
// What is here runs for such a title alone.

// sameRound is how soon the next search of a version is one with that of another.
const sameRound = time.Hour

// review is the search of a step.
func (p *pass) review(ctx context.Context, t *core.Title, profile string) (out core.KeepReview, err error) {
	switch {
	case p.several && p.up == nil && p.Version != nil:
		out, err = p.reviewVersion(ctx, t, profile)
	case p.Review != nil:
		out, err = p.Review(ctx, t, profile)
	default:
		out.Eligible, err = p.Search(ctx, t, profile)
	}
	return out, err
}

// searchVersion is review for whoever wants the releases alone.
func (p *pass) searchVersion(ctx context.Context, t *core.Title, profile string) ([]core.Release, error) {
	out, err := p.review(ctx, t, profile)
	return out.Eligible, err
}

func (p *pass) reviewVersion(ctx context.Context, t *core.Title, profile string) (core.KeepReview, error) {
	jobs, err := p.Store.Searching(ctx, p.job)
	if err != nil {
		return core.KeepReview{}, err
	}
	q := core.KeepRound{Profile: profile, Now: p.now, Since: p.job.CreatedAt}
	for _, o := range jobs {
		if o.Due(p.now.Add(sameRound)) {
			q.Due = append(q.Due, o.Profile)
		} else {
			q.Beside = append(q.Beside, o.Profile)
		}
	}
	out, asked, err := p.Version(ctx, t, q)
	if len(out.Steps) == len(out.Eligible) {
		p.steps = map[string]int{}
		for i, r := range out.Eligible {
			p.steps[sameRelease(r)] = out.Steps[i]
		}
	}
	jobs = slices.DeleteFunc(jobs, func(o keep.VersionJob) bool { return !slices.Contains(asked, o.Profile) })
	if len(jobs) == 0 {
		return out, err
	}
	next, werr := p.Store.WakeVersions(ctx, jobs)
	if werr != nil {
		return core.KeepReview{}, werr
	}
	p.next = next
	return out, err
}

// followsOther reports whether j waits for the add of another version that is still open:
// its sources are asked nothing until that has ended, as they are not for its own. The add
// says so, and not the job's last note of the torrent: that can be an account's no. Of an
// account that cannot be read nobody learns it, and then it goes on. So it does past what a
// person refuses its title t since, by any ID that it was noted with.
func (p *pass) followsOther(ctx context.Context, j keep.Job, t *core.Title) (bool, error) {
	if !p.several || j.Outcome != keep.JobDownloading {
		return false, nil
	}
	known := slices.DeleteFunc(j.HadToDoWith(), func(hash string) bool {
		return slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool {
			return a.Content == hash && p.refuses(t, core.Release{ID: a.ReleaseID, Protocol: core.ProtocolTorrent, InfoHash: hash})
		})
	})
	open, err := p.Store.OpenAdds(ctx, known)
	if err != nil || len(open) == 0 || p.load(ctx, p.now) != nil {
		return false, err
	}
	return slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return !a.Left && slices.ContainsFunc(known, func(hash string) bool { return slices.Contains(open[hash], a.Fingerprint) })
	}), nil
}

// sameRelease names what one source calls the same, or the torrent.
func sameRelease(r core.Release) string { return cmp.Or(r.TorrentInfoHash(), r.IndexerID+" "+r.ID) }

// sameQuality tells whether two releases are of one quality, nil if nobody asks: only
// NZBs and what another version has are chosen by that. Of a search for a version it is what
// that said (core.KeepReview.Steps).
func (p *pass) sameQuality() func(string, core.Release, core.Release) bool {
	if p.steps != nil {
		return func(_ string, a, b core.Release) bool {
			x, known := p.steps[sameRelease(a)]
			y, ok := p.steps[sameRelease(b)]
			return known && ok && x == y
		}
	}
	if p.Usenet != nil {
		return p.Usenet.SameQuality
	}
	return nil
}

// take ends the walk of a step with d, the copy in a torrent that another version has.
func (p *pass) take(d decision, rel core.Release, r runner.Result) runner.Result {
	if r.Search != nil {
		r.Search.Why = keep.ChoseHeld
	}
	note(&r, keep.Attempt{ReleaseID: rel.ID, Outcome: "matched", Content: rel.InfoHash})
	r.Verdict, r.Err, r.Found, r.FoundContent = runner.Matched, nil, "", ""
	d.result, d.uncached = r, true
	p.took = &d
	return r
}

// lastResort is for an episode whose step ended with nothing left to try, r: it takes the
// file that a torrent of another version has for it, though no search lists that for it.
// While none of its sources has answered, or its look for one that is missing is still to
// come, they can have something of its own.
func (p *pass) lastResort(ctx context.Context, j keep.Job, t *core.Title, exact bool, searched, r runner.Result, now time.Time) bool {
	if !p.several || exact || p.up != nil || r.Settle != nil || r.Verdict != runner.NoRelease && r.Verdict != runner.Exhausted {
		return false
	}
	if searched.Nobody || looksMore(j, &core.KeepGapError{Until: searched.Source, Err: core.ErrSourceUnavailable}, now) {
		return false
	}
	d, ok := p.fromHeld(ctx, j, t, p.profile, true, now)
	if ok {
		d.result.Search, d.result.Coverage = r.Search, r.Coverage
		p.took = &d
	}
	return ok
}

package resolver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A title that is kept in several versions has its sources asked once in a round, for all
// versions that are to be searched for then. What they answered is kept in memory as it
// came, and the version that comes next ranks it for itself: by its own profile, and by the
// blocks and pins there are by then. It goes without a source only if its own profile may
// use that. After a restart, or once the title made room for others, there is no such
// answer, and the version asks for itself as a title in one version does.

const (
	// keepRoundTime is how long an answer serves the other versions of its title.
	keepRoundTime = time.Hour
	// keepRoundsMost is how many titles have one. The versions of a title follow each other,
	// so the last few are enough. A thousand releases take about 3 MB, and all of them have
	// keepRoundsRows at most; the last title stays whatever it has, for its versions are next.
	keepRoundsMost = 8
	keepRoundsRows = 10_000
)

// keepRound is what the sources had for a title.
type keepRound struct {
	title      core.RatingKey
	at         time.Time
	search     core.SearchRequest // its Sources are all that were asked
	rows       []core.Release
	private    []string // core.PrivateHashes
	answers    *core.SourceAnswers
	coverage   *core.SearchCoverage
	gather     *core.SearchGather
	incomplete error
	usenet     bool // its NZBs were kept too
}

// keepRounds are those of the last titles, the oldest first. They are no setting's: every
// change of the settings drops them (Service.UpdateConfig).
type keepRounds struct {
	mu   sync.Mutex
	last []*keepRound
	gen  int // changes of the settings
	// sweep is the one timer, which empties the memory an hour after the last was put there:
	// before that whoever asks leaves out what is too old. It runs only while there is any.
	sweep  *time.Timer
	closed bool
}

// drops takes those out that out names.
func (k *keepRounds) drops(out func(*keepRound) bool) {
	k.last = slices.DeleteFunc(k.last, out)
	if len(k.last) == 0 && k.sweep != nil {
		k.sweep.Stop()
		k.sweep = nil
	}
}

func (k *keepRounds) of(title core.RatingKey, now time.Time) (r *keepRound, gen int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.drops(func(r *keepRound) bool { return !now.Before(r.at.Add(keepRoundTime)) })
	if i := slices.IndexFunc(k.last, func(r *keepRound) bool { return r.title == title }); i >= 0 {
		r = k.last[i]
	}
	return r, k.gen
}

func (k *keepRounds) put(r *keepRound, gen int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if gen != k.gen || k.closed {
		return
	}
	k.last = append(slices.DeleteFunc(k.last, func(o *keepRound) bool { return o.title == r.title }), r)
	rows := 0
	for _, o := range k.last {
		rows += len(o.rows)
	}
	for len(k.last) > 1 && (len(k.last) > keepRoundsMost || rows > keepRoundsRows) {
		rows -= len(k.last[0].rows)
		k.last = slices.Delete(k.last, 0, 1)
	}
	if k.sweep != nil {
		k.sweep.Stop()
	}
	var sweep *time.Timer
	sweep = time.AfterFunc(keepRoundTime, func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.sweep == sweep {
			k.drops(func(*keepRound) bool { return true })
		}
	})
	k.sweep = sweep
}

// drop empties the memory: the settings are not what they were.
func (k *keepRounds) drop() { k.end(false) }

// close is drop for good.
func (k *keepRounds) close() { k.end(true) }

func (k *keepRounds) end(closed bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.gen++
	k.closed = k.closed || closed
	k.drops(func(*keepRound) bool { return true })
}

// roundServes reports whether r answers search for the version of q: it began after the
// version was to be searched for, all that this may ask was asked, and nothing that this
// goes without can be asked by now.
func (s *Service) roundServes(r *keepRound, q core.KeepRound, search core.SearchRequest) bool {
	if r == nil || q.Since.After(r.at) || s.keepsNZBs() && !r.usenet || !r.search.Sources.AsksAllOf(search.Sources) {
		return false
	}
	asked, own := r.search, search.Sources
	asked.Sources, search.Sources = nil, nil
	if !reflect.DeepEqual(asked, search) {
		return false
	}
	if s.missingOf(r, own) == nil {
		return true
	}
	var at time.Time
	if r.answers != nil { // nil: there was nobody to ask
		at, _ = r.answers.For(own).Again()
	}
	if at.IsZero() {
		at = r.at.Add(nobodyFor)
	}
	return q.Now.Before(at)
}

// missingOf is what the round went without for a version that may ask those of own: when to
// ask again, and whether anybody answered, is by its own sources.
func (s *Service) missingOf(r *keepRound, own *core.SourcePolicy) error {
	if r.answers != nil && !r.answers.MissingFor(own) {
		return nil
	}
	return s.keepVerdict(r.coverage, r.gather, r.answers.For(own), r.incomplete)
}

// ReviewVersionForKeep is ReviewForKeep for one version of a title that is kept in several.
// If this round's answer for the title serves it, no source is asked. Else the sources of
// q.Due are asked with its own, and asked are those of q.Due and q.Beside who have their
// answer with that. A title whose release a strict pin chooses asks nobody.
func (s *Service) ReviewVersionForKeep(ctx context.Context, t *core.Title, q core.KeepRound) (review core.KeepReview, asked []string, err error) {
	if t == nil || core.ExplicitPlay(ctx) {
		return review, nil, core.ErrNotFound
	}
	p, ok := core.FindProfile(s.qualityCfg().Profiles, q.Profile)
	if !ok {
		return review, nil, ErrUnknownProfile
	}
	ctx = keepLane(ctx)
	sources := s.keepSourcesNow()
	ctx, own := core.WithSearchCoverage(ctx)
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, _ = core.WithPrivateHashes(ctx)
	review.Eligible, err = s.rankForKeep(ctx, t, q.Profile, &review, s.normalizeSearchResults, nil, func(ctx context.Context, search core.SearchRequest) ([]core.Release, func() error) {
		r, gen := s.keepRounds.of(t.Key, q.Now)
		if !s.roundServes(r, q, search) {
			search := search
			search.Sources = sources(append([]string{q.Profile}, q.Due...)...)
			r = s.askRound(ctx, t.Key, q.Now, search)
			if ctx.Err() == nil {
				s.keepRounds.put(r, gen)
				for _, profile := range slices.Concat(q.Due, q.Beside) {
					if _, ok := core.FindProfile(s.qualityCfg().Profiles, profile); ok && r.search.Sources.AsksAllOf(sources(profile)) {
						asked = append(asked, profile)
					}
				}
			}
		}
		core.NotePrivateHashes(ctx, r.private)
		if r.answers != nil {
			own := r.answers.For(search.Sources)
			core.NoteSourceRefusals(ctx, own)
			core.NoteSourceAnswers(ctx, own)
		}
		rule := s.sourceRule(p, true)
		rows := slices.DeleteFunc(slices.Clone(r.rows), func(rel core.Release) bool { return !rule.takes(rel) })
		return rows, func() error {
			return errors.Join(s.missingOf(r, search.Sources), s.keepVerdict(own, gather, nil, nil)) // own: what the title itself lacks
		}
	})
	return review, asked, s.unjudged(own, err)
}

// askRound asks the sources of search, which are those of one version and of all that are
// due with it. What it misses is noted on none outside: it can be nothing to that version.
func (s *Service) askRound(ctx context.Context, title core.RatingKey, now time.Time, search core.SearchRequest) *keepRound {
	ctx, coverage := core.WithSearchCoverage(core.WithoutSearchCoverage(ctx))
	ctx, gather, _ := core.WithSearchGather(ctx)
	ctx, private := core.WithPrivateHashes(ctx)
	ctx, _ = core.WithSourceAnswers(ctx)
	r := &keepRound{title: title, at: now, search: search, coverage: coverage, gather: gather, usenet: s.keepsNZBs()}
	r.rows, r.answers, r.incomplete = s.askForTitle(ctx, search, coverage, gather)
	r.private = private.Hashes()
	return r
}

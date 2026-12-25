package core

import (
	"context"
	"slices"
	"sync"
	"time"
)

type fewRequestsKey struct{}

// WithFewRequests holds a Keep search to at most two charged requests at each
// source, one at an add-on or a source plugin, and to what is left of a quarter of
// a source's day after all that Keep asked it. What it leaves out is not missing: its answer counts as complete, but it
// is never stored as what a full search of that source would find.
func WithFewRequests(ctx context.Context) context.Context {
	return context.WithValue(ctx, fewRequestsKey{}, true)
}

// FewRequests reports whether ctx is WithFewRequests' and Keep's.
func FewRequests(ctx context.Context) bool {
	few, _ := ctx.Value(fewRequestsKey{}).(bool)
	return few && KeepWork(ctx)
}

// SourceAnswer is how a source took part in a search.
type SourceAnswer uint8

const (
	SourceAnswered SourceAnswer = iota // it answered, now or for an earlier search
	SourceFailed                       // it was asked and gave no answer
	SourceHeld                         // it was not asked, but can be at another time
	SourceRefused                      // Keep cannot ask it
	SourceUnused                       // it has nothing it could be asked for the title
)

// SourceAnswers records what became of a Keep search at each of its sources.
type SourceAnswers struct {
	mu               sync.Mutex
	noted            bool
	answered, failed int
	held             bool
	until            time.Time // the first known time one that is missing can be asked
	near             bool      // one that is missing only waits for its turn, and that is near
	missing          []IndexerSource
	kinds            []string
	parts            []sourcePart
}

// sourcePart is the part of one source in a search of several.
type sourcePart struct {
	of   IndexerSource
	part *SourceAnswers
}

type sourceAnswersKey struct{}

// WithSourceAnswers returns ctx with a record of what the sources of its Keep
// search do.
func WithSourceAnswers(ctx context.Context) (context.Context, *SourceAnswers) {
	a := &SourceAnswers{}
	return context.WithValue(ctx, sourceAnswersKey{}, a), a
}

// NoteSourceAnswer records one source's part, with the kinds of its refusal
// (KeepCoverage). until is when it can be asked for what is missing of its answer, zero
// when nothing is or when that is not known.
func NoteSourceAnswer(ctx context.Context, how SourceAnswer, until time.Time, kinds ...string) {
	a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noted = true
	switch how {
	case SourceAnswered:
		a.answered++
	case SourceFailed:
		a.failed++
	case SourceHeld:
		a.held = true
	}
	a.until = earlier(a.until, until)
	a.kinds = append(a.kinds, kinds...)
}

// NoteSourceNear records that a source is missing only because Ether keeps its pace,
// and that its turn is near.
func NoteSourceNear(ctx context.Context) {
	if a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.near = true
	}
}

// NoteSourceMissing records that s is missing, or a part of its answer.
func NoteSourceMissing(ctx context.Context, s IndexerSource) {
	if a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.missing = append(a.missing, s)
	}
}

// MissingFor reports whether one that is missing may be asked under p: a search made for
// several asks more than one of them may use. Where nobody is named it can be anyone.
func (a *SourceAnswers) MissingFor(p *SourcePolicy) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.missing) == 0 || slices.ContainsFunc(a.missing, p.MayAsk)
}

// NoteSourcePart is NoteSourceAnswers for what the source of did, by itself (For).
func NoteSourcePart(ctx context.Context, of IndexerSource, part *SourceAnswers) {
	NoteSourceAnswers(ctx, part)
	if a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers); a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.parts = append(a.parts, sourcePart{of, part})
	}
}

// For is the record of the sources that may be asked under p, as a search for p alone
// would have it: one search can be for several. If nobody is named it is all of a.
func (a *SourceAnswers) For(p *SourcePolicy) *SourceAnswers {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	parts := slices.Clone(a.parts)
	a.mu.Unlock()
	if len(parts) == 0 {
		return a
	}
	ctx, own := WithSourceAnswers(context.Background())
	for _, s := range parts {
		if p.MayAsk(s.of) {
			NoteSourceAnswers(ctx, s.part)
		}
	}
	return own
}

// earlier is the first of two times, of which zero is none.
func earlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// NoteSourceAnswers adds to ctx's record what from has: of a request that
// several searches share.
func NoteSourceAnswers(ctx context.Context, from *SourceAnswers) {
	a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers)
	if a == nil || from == nil {
		return
	}
	from.mu.Lock()
	noted, answered, failed, held, until, near, kinds, missing, parts := from.noted, from.answered, from.failed, from.held, from.until, from.near, slices.Clone(from.kinds), slices.Clone(from.missing), slices.Clone(from.parts)
	from.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noted, a.held, a.near = a.noted || noted, a.held || held, a.near || near
	a.answered, a.failed = a.answered+answered, a.failed+failed
	a.until = earlier(a.until, until)
	a.kinds, a.missing, a.parts = append(a.kinds, kinds...), append(a.missing, missing...), append(a.parts, parts...)
}

// Noted reports whether any source's part was recorded.
func (a *SourceAnswers) Noted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.noted
}

// Answered reports whether at least one source answered.
func (a *SourceAnswers) Answered() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.answered > 0
}

// Again is the first known time one of the sources that are missing can be asked, whatever
// else is missing, and zero if none is known. near is NoteSourceNear's.
func (a *SourceAnswers) Again() (at time.Time, near bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.until, a.near
}

// Refusals are the kinds of the refusals (KeepCoverage), sorted.
func (a *SourceAnswers) Refusals() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	kinds := slices.Clone(a.kinds)
	slices.Sort(kinds)
	return slices.Compact(kinds)
}

// Unasked reports whether no source could be asked; then held reports whether
// one can be at another time, and until when the first can, zero when that is
// not known.
func (a *SourceAnswers) Unasked() (unasked, held bool, until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.answered+a.failed == 0, a.held, a.until
}

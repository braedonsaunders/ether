package core

import (
	"context"
	"slices"
	"sync"
	"time"
)

type fewRequestsKey struct{}

// WithFewRequests holds a Keep search to at most two charged requests at each
// source, one at an add-on or a source plugin, and to a quarter of a source's
// day. What it leaves out is not missing: its answer counts as complete, but it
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
	answered, failed int
	held             bool
	until            time.Time // the first time a held one can be asked
	kinds            []string
}

type sourceAnswersKey struct{}

// WithSourceAnswers returns ctx with a record of what the sources of its Keep
// search do.
func WithSourceAnswers(ctx context.Context) (context.Context, *SourceAnswers) {
	a := &SourceAnswers{}
	return context.WithValue(ctx, sourceAnswersKey{}, a), a
}

// NoteSourceAnswer records one source's part, with the kinds of its refusal
// (KeepCoverage). until is when one that was held can be asked, zero when that
// is not known.
func NoteSourceAnswer(ctx context.Context, how SourceAnswer, until time.Time, kinds ...string) {
	a, _ := ctx.Value(sourceAnswersKey{}).(*SourceAnswers)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch how {
	case SourceAnswered:
		a.answered++
	case SourceFailed:
		a.failed++
	case SourceHeld:
		a.held = true
		if !until.IsZero() && (a.until.IsZero() || until.Before(a.until)) {
			a.until = until
		}
	}
	a.kinds = append(a.kinds, kinds...)
}

// Answered reports whether at least one source answered.
func (a *SourceAnswers) Answered() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.answered > 0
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

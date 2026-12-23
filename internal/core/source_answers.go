package core

import (
	"context"
	"slices"
	"sync"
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
	SourceFailed                       // it gave no answer, or was not asked for a time
	SourceRefused                      // Keep cannot ask it (KeepCoverage kinds)
	SourceUnused                       // it has nothing it could be asked for the title
)

// SourceAnswers records what became of a Keep search at each of its sources.
type SourceAnswers struct {
	mu               sync.Mutex
	answered, failed int
	refused          []string
}

type sourceAnswersKey struct{}

// WithSourceAnswers returns ctx with a record of what the sources of its Keep
// search do.
func WithSourceAnswers(ctx context.Context) (context.Context, *SourceAnswers) {
	a := &SourceAnswers{}
	return context.WithValue(ctx, sourceAnswersKey{}, a), a
}

// NoteSourceAnswer records one source's part, with the kinds of its refusal.
func NoteSourceAnswer(ctx context.Context, how SourceAnswer, kinds ...string) {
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
	case SourceRefused:
		a.refused = append(a.refused, kinds...)
	}
}

// Answered reports whether at least one source answered.
func (a *SourceAnswers) Answered() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.answered > 0
}

// Unasked reports whether no source could be asked, and the kinds of the
// refusals (KeepCoverage): none when there is no source for the title.
func (a *SourceAnswers) Unasked() (kinds []string, unasked bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.answered+a.failed > 0 {
		return nil, false
	}
	kinds = slices.Clone(a.refused)
	slices.Sort(kinds)
	return slices.Compact(kinds), true
}

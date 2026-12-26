package frontend

import (
	"context"
	"errors"
	"time"
)

// HomeSourceIssue comes from the source adapter that observed a failure.
type HomeSourceIssue struct {
	PluginID string
	Name     string
	Err      error
}

type homeSourceReporterKey struct{}

func WithHomeSourceReporter(ctx context.Context, report func(HomeSourceIssue)) context.Context {
	return context.WithValue(ctx, homeSourceReporterKey{}, report)
}

// ReportHomeSourceFailure is for an external source failure already
// identified by its adapter. It does not classify errors from page reads. The
// page lacks something, but nobody waits for a source that has failed.
func ReportHomeSourceFailure(ctx context.Context, issue HomeSourceIssue) {
	ReportHomeWorkLater(ctx)
	if report, _ := ctx.Value(homeSourceReporterKey{}).(func(HomeSourceIssue)); report != nil {
		report(issue)
	}
}

// FailedSourceRetry is how soon a page that lacks the rows of a failed source is made again.
const FailedSourceRetry = 15 * time.Second

// SourceLate tells a source of rows that is slow, still at work or held up by a busy
// database, which a page can wait for, from one that has failed. Waiting for that would only
// keep the other rows from the person.
func SourceLate(err error) bool {
	return errors.Is(err, ErrPreparing) || errors.Is(err, ErrNotAvailable) || errors.Is(err, ErrLiveGuideStale) || errors.Is(err, context.DeadlineExceeded)
}

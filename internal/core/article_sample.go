package core

import (
	"context"
	"errors"
)

// ErrSampledArticlesAbsent carries a missing verdict based entirely on
// explicit absence across providers, even if the check was interrupted.
var ErrSampledArticlesAbsent error = sampledArticlesAbsent{ErrArticleMissing}

type sampledArticlesAbsent struct{ error }

func (e sampledArticlesAbsent) Unwrap() error { return e.error }

// ArticleSampleVerdict reports what the observations establish. Confirmed
// damage wins over incomplete coverage, including a canceled sample.
func ArticleSampleVerdict(ctx context.Context, planned, observed, damaged int) string {
	switch {
	case damaged > 0:
		return "sampled-damaged"
	case ctx.Err() != nil || planned == 0 || observed < planned:
		return "inconclusive"
	default:
		return "sampled-healthy"
	}
}

type everyAccountDenied struct{ error }

func (e everyAccountDenied) Unwrap() error { return e.error }

// WithEveryAccountDenied marks err as proof that an article is gone: every configured
// account was asked for it and said no, now or a moment ago. It is Ether's own note
// about a copy. What the health hub is told rests on ConfirmedArticleAbsence alone.
func WithEveryAccountDenied(err error) error { return everyAccountDenied{err} }

func EveryAccountDenied(err error) bool { return errors.As(err, new(everyAccountDenied)) }

type unansweredProvider struct{ error }

func (e unansweredProvider) Unwrap() error { return e.error }

// WithUnansweredProvider leaves the read failure intact but records that
// another provider might still have a good article.
func WithUnansweredProvider(err error) error { return unansweredProvider{err} }

// ConclusiveDamage reports whether a failure can count against the copy.
// It does not decide whether to retry, repair or switch copies.
func ConclusiveDamage(err error) bool { return !errors.As(err, new(unansweredProvider)) }

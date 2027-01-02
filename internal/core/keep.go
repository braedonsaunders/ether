package core

import (
	"context"
	"fmt"
	"time"
)

// ErrWaitingForSlot lets a job distinguish local contention from a full account.
var ErrWaitingForSlot = fmt.Errorf("waiting for a free slot: %w", ErrBudgetExhausted)

type keepAddKey struct{}

// WithKeepAdd marks ctx as an owner's Keep press being carried out: work
// that may add a release to a provider account ahead of any Play, so the
// title is ready when someone presses Play. It runs in the ask lane and
// yields to anyone playing at the indexer pacer, the account semaphore and
// the account pacer. An explicit Play mark takes playback priority.
func WithKeepAdd(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepAddKey{}, true)
}

// KeepAdd reports whether ctx carries the keep-add mark.
func KeepAdd(ctx context.Context) bool {
	return ctx.Value(keepAddKey{}) != nil
}

type keptBackgroundKey struct{}

// WithKeptBackground marks ctx as background work for a kept title, such as
// reading account lists to confirm a kept release is still held. It reads
// only unless carried as a hint on an explicit Play.
func WithKeptBackground(ctx context.Context) context.Context {
	return context.WithValue(ctx, keptBackgroundKey{}, true)
}

// KeptBackground reports whether ctx carries the kept-background mark.
func KeptBackground(ctx context.Context) bool {
	return ctx.Value(keptBackgroundKey{}) != nil
}

// KeepWork reports work done for Keep independently of playback.
// An explicit Play may carry either mark as a hint for a later binding.
func KeepWork(ctx context.Context) bool {
	return (KeepAdd(ctx) || KeptBackground(ctx)) && !ExplicitPlay(ctx)
}

// KeepPlay reports explicit playback carrying a Keep hint.
func KeepPlay(ctx context.Context) bool {
	return (KeepAdd(ctx) || KeptBackground(ctx)) && ExplicitPlay(ctx)
}

type patientAnswersKey struct{}

// WithPatientAnswers marks background work that can wait seconds for the local
// catalogue where somebody at a screen can't.
func WithPatientAnswers(ctx context.Context) context.Context {
	return context.WithValue(ctx, patientAnswersKey{}, true)
}

// PatientAnswers reports work marked by WithPatientAnswers.
func PatientAnswers(ctx context.Context) bool {
	patient, _ := ctx.Value(patientAnswersKey{}).(bool)
	return patient
}

type homeSinceKey struct{}

// WithHomeSince has a ranking for Keep believe that a film's home release posted
// since then is one, though its known date is ahead. Only what the feeds brought is
// ranked so; Play and every search go by the date.
func WithHomeSince(ctx context.Context, since time.Time) context.Context {
	return context.WithValue(ctx, homeSinceKey{}, since)
}

// HomeSince is that time, zero for none.
func HomeSince(ctx context.Context) time.Time {
	since, _ := ctx.Value(homeSinceKey{}).(time.Time)
	return since
}

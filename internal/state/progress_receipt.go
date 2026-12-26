package state

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type progressReceiptKey struct{}

// ProgressWithReceipt commits receipt, watch state and history together. The
// callback may run again after a row conflict and must use only the supplied
// transaction. This synchronous path never acknowledges an outbox-only write:
// while the writer is held the position waits in the queue, and the app is told
// to send its report again for the receipt. The next command of the session waits
// for this one, so a person would.
func (s *State) ProgressWithReceipt(ctx context.Context, user int64, key core.RatingKey, position, duration time.Duration, status string, receipt func(*sql.Tx) error) error {
	if receipt == nil {
		return errors.New("state: missing progress receipt")
	}
	return s.writeOrQueue(ctx, 1, func(ctx context.Context) error {
		return s.progressWithReceipt(ctx, user, key, position, duration, status, receipt)
	}, func() error {
		if _, err := s.submitProgress(ctx, user, key, position, duration, status); err != nil {
			return err
		}
		return &frontend.SessionBusyError{RetryAfter: time.Second}
	})
}

func (s *State) progressWithReceipt(ctx context.Context, user int64, key core.RatingKey, position, duration time.Duration, status string, receipt func(*sql.Tx) error) error {
	ctx = context.WithValue(ctx, progressReceiptKey{}, receipt)
	return s.progressAt(ctx, user, key, progressWrite{
		offset: max(0, position), duration: duration, state: status, origin: originFrom(ctx),
		timelineState: frontend.TimelineStatus(ctx), discAuthored: core.DiscNavigation(ctx),
	})
}

// AcceptProgress commits a timeline before returning and hands notification
// delivery to the caller. Durable state/history/journal writes remain in the
// transaction; subscribers may perform slow work only after acceptance. While the
// writer is held it is accepted into the queue, which tells them itself.
func (s *State) AcceptProgress(ctx context.Context, user int64, key core.RatingKey, position, duration time.Duration, status string) (func(), error) {
	var events []Event
	queue := func() error {
		_, err := s.submitProgress(ctx, user, key, position, duration, status)
		return err
	}
	if s.pending != nil && s.pending.has(progressKey{user: user, key: key}) && s.pending.room(1) {
		// The writer is held, and the report before this one waits there.
		if err := queue(); !errors.Is(err, core.ErrNotAvailable) {
			return func() {}, err
		}
	}
	err := s.writeOrQueue(ctx, 1, func(ctx context.Context) error {
		ctx = context.WithValue(ctx, acceptedEventsKey{}, &events)
		return s.progressWithReceipt(ctx, user, key, position, duration, status, func(*sql.Tx) error { return nil })
	}, queue)
	if err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		for _, event := range events {
			s.emit(event)
		}
	}), nil
}

type acceptedEventsKey struct{}

package debrid

import (
	"context"
	"errors"
	"sync/atomic"
)

// ErrKeepRequestsSpent ends a Keep read that needs another request than its
// caller has left (WithKeepRequests). It says nothing about the account, and
// the caller makes the read again with a new allowance.
var ErrKeepRequestsSpent = errors.New("debrid: the requests for this step are used up")

type keepRequestsKey struct{}

// WithKeepRequests lets n requests leave for what is read under the context.
// What is read for every title, the account's list and its newest page, does
// not count.
func WithKeepRequests(ctx context.Context, n int64) context.Context {
	left := new(atomic.Int64)
	left.Store(n)
	return context.WithValue(ctx, keepRequestsKey{}, left)
}

func keepShared(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepRequestsKey{}, (*atomic.Int64)(nil))
}

// SpendKeepRequest takes one request from the context's allowance, if it has
// one, just before the request leaves.
func SpendKeepRequest(ctx context.Context) error {
	if left, _ := ctx.Value(keepRequestsKey{}).(*atomic.Int64); left != nil && left.Add(-1) < 0 {
		return ErrKeepRequestsSpent
	}
	return nil
}

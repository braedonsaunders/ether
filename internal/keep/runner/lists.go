package runner

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/keep"
)

// listsATurn bounds what a turn does for lists, twice: it lets go of what has left
// them after its jobs, and does the rest after its shows. The next turn runs what
// that made due first.
const listsATurn = 64

// listsTurn does what is to be done for the lists that keep titles, piece by piece:
// next is Lists.Depart or Lists.Next.
// woken is closed by a wake since the turn began: what a person did comes first, but
// for one piece, so that lists have their turn however often somebody does something.
// A piece that failed is put off and only told of. It returns how much it did, but for
// readings with nothing new, and how long until there is more, zero for a change.
func (w worker) listsTurn(ctx context.Context, woken <-chan struct{}, next func(context.Context) (bool, time.Duration, error)) (progress int, wait time.Duration, err error) {
	for i := range listsATurn {
		select {
		case <-woken:
			if i > 0 {
				return progress, time.Millisecond, nil
			}
		default:
		}
		w.seams.note("lists")
		did, wait, err := next(ctx)
		if ctx.Err() != nil || errors.Is(err, keep.ErrNotLeader) {
			return progress, 0, errors.Join(err, ctx.Err())
		}
		if !did && wait > 0 { // it is not known whether an older server is there
			report(ctx, err)
			err = nil
		}
		if !did {
			return progress, wait, err
		}
		report(ctx, err)
		if !w.lists.Quiet() {
			progress++
		}
	}
	return progress, time.Millisecond, nil
}

package sessions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"

	"github.com/braedonsaunders/ether/internal/clusterplayback/playstate"
)

// A restore that fails while the database answers late, or not at all, has
// learned nothing about the play, whatever the failure looks like by then: a
// bounded check gave up, a source was not found in its time. Only a play known
// to be over is missing. Every other one is asked for again.

// errRestoreLate is such a failure. No other server has the play to answer for
// it, so the request is not passed on.
var errRestoreLate = fmt.Errorf("%w: the database answered late", errPlayPending)

// lateAnswer is as long as one statement of a restore may take for a failure of
// the restore still to say something about the play.
const lateAnswer = 500 * time.Millisecond

type restoreWatch struct {
	stats *store.QueryStats
	// again reads the play's record once more. It is set as soon as the restore
	// knows that there is one.
	again func(context.Context) error
}

func watchRestore(ctx context.Context) (context.Context, *restoreWatch) {
	ctx, stats := store.WithQueryStats(ctx)
	stats.TrackLongestStatement()
	return ctx, &restoreWatch{stats: stats}
}

// unanswered is the failure of a read of a play's record: one the database did
// not answer says nothing about the play either.
func unanswered(err error) error {
	if store.IsTemporary(err) {
		return errRestoreLate
	}
	return err
}

// judge says what a restore that ended with err answers.
func (w *restoreWatch) judge(ctx context.Context, err error) error {
	switch {
	case err == nil, errors.Is(err, playstate.ErrPending), errors.Is(err, core.PlaybackPolicyUnavailable):
		return err
	case store.IsTemporary(err):
		return errRestoreLate
	case errors.Is(err, core.ErrUnauthorized), w.again == nil, !w.late(ctx):
		return err
	}
	return errRestoreLate
}

func (w *restoreWatch) late(ctx context.Context) bool {
	if _, longest := w.stats.LongestStatement(); longest >= lateAnswer {
		return true
	}
	ask, cancel := context.WithTimeout(context.WithoutCancel(ctx), lateAnswer)
	defer cancel()
	return store.IsTemporary(w.again(ask))
}

package sessions

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestRestoreTheDatabaseDidNotAnswerIsAskedForAgain(t *testing.T) {
	answers := func(context.Context) error { return nil }
	silent := func(context.Context) error { return context.DeadlineExceeded }
	for _, c := range []struct {
		name  string
		err   error
		again func(context.Context) error
		asked bool
	}{
		{"the statement ran out of time", context.DeadlineExceeded, nil, true},
		{"the connection was lost", driver.ErrBadConn, nil, true},
		{"nothing found while the database went quiet", core.ErrNotAvailable, silent, true},
		{"the play lost on the way to a source", core.ErrNotFound, silent, true},
		{"another server's lease still runs", errPlayPending, silent, true},
		{"nothing found by a database that answers", core.ErrNotAvailable, answers, false},
		{"there is no record", core.ErrNotFound, nil, false},
		{"not this viewer's play", core.ErrUnauthorized, silent, false},
	} {
		ctx, watch := watchRestore(context.Background())
		watch.again = c.again
		got := watch.judge(ctx, c.err)
		if askAgain(got) != c.asked {
			t.Errorf("%s: %v answered %v", c.name, c.err, got)
		}
		if !c.asked && !errors.Is(got, c.err) {
			t.Errorf("%s: %v became %v", c.name, c.err, got)
		}
	}
	// Every adapter's error writer answers this 503, not 404.
	ctx, watch := watchRestore(context.Background())
	got := watch.judge(ctx, context.DeadlineExceeded)
	if code, _, seconds := frontend.PlaybackPending(got); code != frontend.SessionServerGoneCode || seconds == 0 {
		t.Errorf("a late restore is not told to ask again: %q %d", code, seconds)
	}
}

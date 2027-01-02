package clusterplayback

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/placement"
)

// A database that gives no answer ends nothing that was granted before: what was
// last read of a running conversion stands, and its clock stands still, until an
// answer says otherwise. Door, input and worker all read through here. Nothing is
// granted this way: what was never read needs an answer.

const (
	// askBriefly bounds a question about a conversion that already runs.
	askBriefly = 500 * time.Millisecond
	// holderTurn is how long after a silence only the holder of an expired
	// coordination takes it up again: as long as it takes until anyone's
	// heartbeat says something.
	holderTurn = 20 * time.Second
	// keptFor bounds how long an answer nobody has asked for again is remembered.
	keptFor = time.Hour
)

type keptAnswer struct {
	value any
	err   error // a definite no, "there is none" included
	read  time.Time
}

// silent reports a database that gave no answer a moment ago, or has not for long
// enough that the server's monitor knows.
func (r *Runtime) silent() bool {
	away := time.Since(time.Unix(0, r.unanswered.Load())) < time.Second || r.o.DatabaseSilent != nil && r.o.DatabaseSilent()
	if away {
		r.lastSilent.Store(time.Now().UnixNano())
	}
	return away
}

// returning reports that the database is silent or has only just come back. A
// server that asked nothing while it was away knows that from its monitor, and
// must not take what the holder could not renew meanwhile.
func (r *Runtime) returning() bool {
	return r.silent() || time.Since(time.Unix(0, r.lastSilent.Load())) < holderTurn ||
		r.o.DatabaseBack != nil && time.Since(r.o.DatabaseBack()) < holderTurn
}

// leaseStands reports whether a coordination still speaks for its holder. One
// that ran out while the database was away does, until the holder has had its
// turn to renew it: whoever asks is that holder, by certificate and epoch.
func (r *Runtime) leaseStands(c Coordinator) bool {
	return c.Deadline.After(time.Now().Add(r.o.ClockSkew)) || r.returning()
}

func (r *Runtime) noAnswer() {
	now := time.Now().UnixNano()
	r.unanswered.Store(now)
	r.lastSilent.Store(now)
}

// answers asks whether the database answers at all, for a check that cannot tell
// a refusal from a failed query.
func (r *Runtime) answers(ctx context.Context) bool {
	if r.silent() {
		return false
	}
	ask, cancel := context.WithTimeout(context.WithoutCancel(ctx), askBriefly)
	defer cancel()
	var one int
	if r.o.DB.QueryRowContext(ask, "SELECT 1").Scan(&one) != nil {
		r.noAnswer()
		return false
	}
	return true
}

func definite(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || errors.Is(err, placement.ErrFenced) || errors.Is(err, ErrDenied) || errors.Is(err, ErrPending)
}

// held asks a question about a running conversion. A definite answer, a no
// included, replaces what was kept. Without one the kept answer stands, and age
// is how long ago it was given.
func held[T any](r *Runtime, ctx context.Context, key string, ask func(context.Context) (T, error)) (value T, age time.Duration, err error) {
	last, known := r.kept.Load(key)
	stands := func() (T, time.Duration, error) {
		k := last.(keptAnswer)
		return k.value.(T), time.Since(k.read), k.err
	}
	if known && r.silent() {
		return stands()
	}
	bounded := ctx
	if known {
		var cancel context.CancelFunc
		bounded, cancel = context.WithTimeout(context.WithoutCancel(ctx), askBriefly)
		defer cancel()
	}
	asked := time.Now()
	value, err = ask(bounded)
	switch {
	case err == nil || definite(err):
		r.kept.Store(key, keptAnswer{value: value, err: err, read: asked})
	case known:
		r.noAnswer()
		return stands()
	}
	return value, 0, err
}

func (r *Runtime) pruneKept() {
	r.kept.Range(func(key, value any) bool {
		if time.Since(value.(keptAnswer).read) > keptFor {
			r.kept.Delete(key)
		}
		return true
	})
}

func (r *Runtime) heldRoute(ctx context.Context, session string) (Route, error) {
	route, _, err := held(r, ctx, "route/"+session, func(ctx context.Context) (Route, error) { return r.route(ctx, session) })
	return route, err
}

func (r *Runtime) heldCoordinator(ctx context.Context, session string) (Coordinator, error) {
	c, age, err := held(r, ctx, "coordinator/"+session, func(ctx context.Context) (Coordinator, error) { return r.CurrentCoordinator(ctx, session) })
	if err == nil && age > 0 && !c.Deadline.IsZero() {
		c.Deadline = c.Deadline.Add(age)
	}
	return c, err
}

func (r *Runtime) heldRecord(ctx context.Context, session string) (placement.Record, error) {
	record, age, err := held(r, ctx, "record/"+session, func(ctx context.Context) (placement.Record, error) {
		return r.o.Placement.Lookup(ctx, session)
	})
	if err == nil && age > 0 {
		record.Deadline = record.Deadline.Add(age)
	}
	return record, err
}

func (r *Runtime) heldGate(ctx context.Context, key operationKey) (operationHistory, error) {
	h, _, err := held(r, ctx, "gate/"+key.Session+"/"+strconv.FormatInt(key.Generation, 10), func(ctx context.Context) (operationHistory, error) {
		return r.readOperationGate(ctx, key)
	})
	return h, err
}

// heldLedger is the ledger as the input of a running conversion is checked
// against it.
type heldLedger struct{ r *Runtime }

func (l heldLedger) Lookup(ctx context.Context, session string) (placement.Record, error) {
	return l.r.heldRecord(ctx, session)
}

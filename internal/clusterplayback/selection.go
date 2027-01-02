package clusterplayback

import (
	"context"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nodewire"
	"github.com/braedonsaunders/ether/internal/placement"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

var (
	ErrNoEligibleTarget  = errors.New("clusterplayback: no eligible transcode target")
	ErrTargetUnavailable = errors.New("clusterplayback: target preflight unavailable")
	// ErrKeptHere is the ordinary case of no eligible target: this server
	// converts the film itself, because no other one converts fewer.
	ErrKeptHere = fmt.Errorf("%w: %w", ErrNoEligibleTarget, core.ErrConvertedHere)
)

// SelectionError describes only pre-reservation observations. It contains no
// node addresses, source facts, request fields or underlying transport errors.
// Exhausted counts advisory pool reads, never retirement or release evidence.
type SelectionError struct {
	Eligible, Exhausted, Unsupported, Unavailable int
	// Reason is the rule that kept the request off the last unsupported target.
	Reason string
	// Missed is why each target that could not be asked gave no answer.
	Missed []Missed
}

// Missed is one server that could not be asked, and why, in words that carry no
// address or transport text.
type Missed struct{ Node, Why string }

// unanswered is why a server could not be asked.
type unanswered string

func (unanswered) Unwrap() error   { return ErrDenied }
func (u unanswered) Error() string { return string(u) }

func (e *SelectionError) missed(node string, err error) {
	e.Unavailable++
	why := unanswered("it could not be asked")
	errors.As(err, &why)
	e.Missed = append(e.Missed, Missed{Node: node, Why: string(why)})
}

// unsupported is ErrUnsupported with the rule that says so.
type unsupported string

func (unsupported) Unwrap() error { return remotetranscode.ErrUnsupported }
func (u unsupported) Error() string {
	return remotetranscode.ErrUnsupported.Error() + ": " + string(u)
}

func (e *SelectionError) unsupported(err error) {
	e.Unsupported++
	var why unsupported
	if errors.As(err, &why) {
		e.Reason = string(why)
	}
}

func (e *SelectionError) Unwrap() error {
	switch {
	case e.Unavailable > 0:
		return ErrTargetUnavailable
	case e.Unsupported > 0:
		return remotetranscode.ErrUnsupported
	case e.Eligible > 0 && e.Exhausted == e.Eligible:
		return placement.ErrCapacity
	default:
		return ErrNoEligibleTarget
	}
}

func (e *SelectionError) Error() string {
	s := fmt.Sprintf("%s (eligible=%d exhausted=%d unsupported=%d unavailable=%d)", e.Unwrap(), e.Eligible, e.Exhausted, e.Unsupported, e.Unavailable)
	if e.Reason != "" {
		s += ": " + e.Reason
	}
	for _, m := range e.Missed {
		s += "; server " + m.Node + ": " + m.Why
	}
	return s
}

// retryTargetCapacity changes an immutable placement operation only after a
// definite capacity refusal. Unknown outcomes retain the exact request for
// reconciliation. A fixed candidate snapshot and node exclusions bound retries;
// every rescore refreshes capacity, eligibility and request-specific support.
func (r *Runtime) retryTargetCapacity(ctx context.Context, q core.HLSRequest, source nodewire.Identity, excluded map[string]bool, target placement.Target, claims []placement.Claim, caps remotetranscode.Capabilities, encoder string, attempt func(placement.Target, []placement.Claim, remotetranscode.Capabilities, string) error) error {
	var candidates []placementCandidate
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := attempt(target, claims, caps, encoder)
		var unknown *placement.UnknownOutcome
		if !errors.Is(err, placement.ErrCapacity) || errors.As(err, &unknown) {
			return err
		}
		excluded[target.NodeID] = true
		if candidates == nil {
			var readErr error
			candidates, readErr = r.placementCandidates(ctx)
			if readErr != nil {
				return readErr
			}
		}
		var selectErr error
		target, claims, caps, encoder, selectErr = r.selectTargetCandidates(ctx, q, excluded, source, candidates)
		if selectErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(selectErr, ErrNoEligibleTarget) {
				return err
			}
			return selectErr
		}
	}
}

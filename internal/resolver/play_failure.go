package resolver

import (
	"errors"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const (
	blockedByOwnerReason = "Blocked for this title by the owner"
	// A block for every title is a bad mark with the reason Block gives it.
	blockedEverywhereReason = "marked bad: blocked by owner"
)

// playFailure adds what became of every copy to a failed play. The error alone
// only speaks for the copies that were opened, so a title whose one good copy
// is blocked reads like an outage. Error stays as it was for the apps; Activity
// reads PlaybackOwnerReason.
type playFailure struct {
	cause  error
	reason string
}

func (e *playFailure) Error() string               { return e.cause.Error() }
func (e *playFailure) Unwrap() error               { return e.cause }
func (e *playFailure) PlaybackOwnerReason() string { return e.reason }

// bareNotAvailable reports an err that says nothing more than core.ErrNotAvailable.
func bareNotAvailable(err error) bool {
	if failure, ok := err.(*playFailure); ok {
		err = failure.cause
	}
	return err == core.ErrNotAvailable
}

// explainPlayFailure wraps err in a playFailure when the candidates say more
// than it does.
func explainPlayFailure(err error, candidates []CandidateTrace) error {
	var explained interface{ PlaybackOwnerReason() string }
	if err == nil || errors.As(err, &explained) ||
		!errors.Is(err, core.ErrNotAvailable) && !errors.Is(err, core.ErrSourceUnavailable) {
		return err
	}
	reason, blocked := failedCopies(candidates)
	var profile *core.NoProfileReleaseError
	if reason == "" || errors.As(err, &profile) && !blocked {
		return err
	}
	return &playFailure{cause: err, reason: reason}
}

// failedCopies counts the copies by what ruled them out. The console
// translates this text (copiesReason in quality-fallback.ts).
func failedCopies(candidates []CandidateTrace) (reason string, blocked bool) {
	// Two passes can rank the same copy; the later verdict stands.
	latest := make(map[string]CandidateTrace, len(candidates))
	for _, c := range candidates {
		if old, seen := latest[c.ReleaseID]; !seen || c.Rejected || !old.Rejected {
			latest[c.ReleaseID] = c
		}
	}
	if len(latest) == 0 {
		return "", false
	}
	labels := [...]string{
		"Blocked by the owner", "Cinema recordings not allowed", "Likely fake",
		"Not ready to play yet", "Failed to open", "Ruled out by other rules", "Not tried",
	}
	var counts [len(labels)]int
	for _, c := range latest {
		counts[failedCopyLabel(c)]++
	}
	parts := make([]string, 0, len(labels))
	for i, n := range counts {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s: %d", labels[i], n))
		}
	}
	return fmt.Sprintf("No playable copy left (%d found). %s", len(latest), strings.Join(parts, ", ")), counts[0] > 0
}

func failedCopyLabel(c CandidateTrace) int {
	switch {
	case !c.Rejected:
		return 6
	case c.Reason == blockedByOwnerReason, c.Reason == blockedEverywhereReason:
		return 0
	case c.Reason == camNotAllowed, c.Reason == "screener not allowed":
		return 1
	case c.Reason == releasepolicy.PostedBeforeHomeRelease, c.Reason == releasepolicy.PostedBeforeScreening:
		return 2
	case errors.Is(c.err, core.ErrNotAvailable):
		return 3
	case c.Attempted:
		return 4
	default:
		return 5
	}
}

package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// RejectSince is Reject where a home release that says it was posted since then is
// taken for one before a known home date. It lifts nothing else: not that a film in its
// first weeks in cinemas has no such date, and not that nobody had seen it yet. With no
// time it is Reject.
func (p MoviePublication) RejectSince(since time.Time, r core.Release) string {
	if !since.IsZero() && !r.PubDate.IsZero() && !r.PubDate.Before(since) && !p.AwaitingHomeDate {
		p.HomeCutoff, p.HomeReleasePending = time.Time{}, false
	}
	return p.Reject(r)
}

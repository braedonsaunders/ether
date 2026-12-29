package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// BelievedSince is what was judged of a film's copy r where a home release that says it
// was posted since then is taken for one, before other copies or the date show it. It
// settles nothing else: not that another film has the same name, and not a copy from the
// film's first days in cinemas or from before it was shown. With no time it is j.
func (j CopyJudgement) BelievedSince(since time.Time, r core.Release) CopyJudgement {
	posted := PostedAt(r)
	if since.IsZero() || posted.IsZero() || posted.Before(since) || j.Use != CopyDoubted || j.Reason == SharedName || j.Reason == TooSoon || !NamesHomeSource(r) {
		return j
	}
	return CopyJudgement{CopyPlays, "posted shortly before the home release"}
}

// Lies reports a copy that is not the film by what was read from its file.
func (j CopyJudgement) Lies() bool {
	return j.Use == CopyRefused && j.Reason == PostedBeforeHomeRelease
}

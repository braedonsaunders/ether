package resolver

import (
	"context"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

var _ core.PreferenceFallbackObserver = (*Service)(nil)

// RecordPreferenceFallback also covers opens that reuse Auto without Resolve.
// Use the same bounded off-request-path queue as ordinary resolve outcomes.
func (s *Service) RecordPreferenceFallback(ctx context.Context, req core.ResolveRequest, played, reason string) {
	if req.Title == nil {
		return
	}
	tr := Trace{At: s.now(), TitleKey: req.Title.Key, ShowKey: req.Title.EpisodeShowKey(), TitleName: consoleTitleName(req.Title), Winner: played, Chooser: chooserAuto,
		Downgrade: fmt.Sprintf("Picked version %s is using Auto: %s", req.Prefer, reason)}
	// Error is surfaced by the history list; Downgrade retains the explanation
	// in the detailed decision, including successful automatic playback.
	tr.Err = tr.Downgrade
	s.addTrace(tr)
	if !core.SpeculativeIndexerWork(ctx) && !core.UnattendedIndexerSearch(ctx) {
		s.queueHistory(tr, nil)
	}
}

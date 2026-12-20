package subtitles

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A saved automatic pick that is a provider's machine translation is looked
// up again for a human subtitle on replay, at most once every
// machineRecheckEvery and only until machineRecheckFor after the pick: no
// more than ten extra searches per viewer, title, language and release. Human
// subtitles for a new release usually appear within days. The first human
// match replaces the pick, which ends the checks. Later ones stay in Search.
const (
	machineRecheckEvery = 3 * 24 * time.Hour
	machineRecheckFor   = 30 * 24 * time.Hour
)

func machineRecheckDue(sel selection, now time.Time) bool {
	if !sel.Machine || now.Sub(sel.At) >= machineRecheckFor {
		return false
	}
	last := sel.At
	if sel.Checked.After(last) {
		last = sel.Checked
	}
	return now.Sub(last) >= machineRecheckEvery
}

// claimMachineRecheck records the check before it searches, so plays that
// overlap do not search twice.
func (s *Service) claimMachineRecheck(path string, sel selection) bool {
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	if b, err := os.ReadFile(path); err == nil {
		var stored selection
		if json.Unmarshal(b, &stored) == nil && stored.ID == sel.ID {
			sel = stored
		}
	}
	now := s.now().UTC()
	if !machineRecheckDue(sel, now) {
		return false
	}
	sel.Checked = now
	raw, err := json.Marshal(sel)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0755) != nil {
		return false
	}
	return s.writeIndexFile(path, raw) == nil
}

// replayMachineSelection handles a saved machine-translated pick. A due
// recheck that finds a human subtitle replaces the pick. Otherwise, with the
// viewer's configured translation enabled, the miss is reported so that
// translation runs, and the saved pick is not shown. Without it, the saved
// pick is shown again.
//
// The recheck download does not spend the automatic budget: that budget
// allows one download per viewer, title and language, and the machine pick
// used it. The rule above bounds the searches, and only the first human match
// is downloaded.
func (s *Service) replayMachineSelection(ctx context.Context, budget *AutomaticBudget, target AutomaticTarget, p AutomaticPlayback, lang, hash string, size int64, cacheRelease string, saved selection, attach func(core.StreamInfo) error) error {
	path := s.indexPath(p.Title, lang, cacheRelease, p.Preferences)
	if s.claimMachineRecheck(path, saved) {
		human, err := s.recheckHuman(ctx, budget, target, p, lang, hash, size, cacheRelease, path)
		status := "none"
		switch {
		case err != nil:
			status = "error"
		case human != nil:
			status = "found"
		}
		s.log.Info("automatic subtitle machine recheck", "viewer", p.Viewer, "key", p.Title.Key, "language", lang, "status", status)
		if errors.Is(err, core.ErrSourceChanged) || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if human != nil {
			return attach(sidecarStream(0, human.languageOr(lang), *human))
		}
	}
	if target.Translates {
		if target.NoMatch != nil {
			target.NoMatch(lang)
		}
		return nil
	}
	return attach(sidecarStream(0, saved.languageOr(lang), saved))
}

// recheckHuman searches for a human subtitle only and saves the first one
// that qualifies under the usual hash, release and same-cut order.
func (s *Service) recheckHuman(ctx context.Context, budget *AutomaticBudget, target AutomaticTarget, p AutomaticPlayback, lang, hash string, size int64, cacheRelease, path string) (*selection, error) {
	ctx = context.WithValue(ctx, automaticHTTPKey{}, budget)
	candidates, err := s.searchProviders(ctx, p.Title, lang, p.Release, hash, size)
	if err != nil {
		return nil, err
	}
	chosen, _ := automaticCandidate(p.Release, lang, p.Preferences, candidates, automaticRules{imax: imaxFits(p)})
	if chosen == nil {
		return nil, nil
	}
	current, err := target.Current(ctx)
	if err != nil {
		return nil, err
	}
	if !sameAutomaticPlayback(p, current) || !slices.Contains(NeededAutomaticLanguages(current), lang) {
		return nil, core.ErrSourceChanged
	}
	id := cacheID(p.Title, chosen.languageMatch.actual, chosen.FileID)
	if !s.cached(id, "srt") || !s.cached(id, "vtt") {
		downloadCtx, err := s.pickPluginSubtitle(ctx, p.Title, *chosen)
		if err == nil {
			_, err = s.fetchAndCache(downloadCtx, id, *chosen, p.Title.Key)
		}
		if err != nil {
			return nil, err
		}
	}
	sel := selection{ProviderTitle: chosen.Provider, ID: id, FileID: chosen.FileID, Language: chosen.languageMatch.actual, LookupLanguage: lang, Release: chosen.Release, At: s.now().UTC(), Forced: chosen.Forced, SDH: chosen.HearingImp, Preference: prefSig(p.Preferences)}
	raw, _ := json.Marshal(sel)
	s.pickMu.Lock()
	err = s.writeIndexFile(path, raw)
	s.pickMu.Unlock()
	if err != nil {
		return nil, err
	}
	return &sel, nil
}

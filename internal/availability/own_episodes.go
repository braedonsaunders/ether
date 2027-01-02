package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// ownFileSource opens the gate for an episode that lies in an owner's folder.
	ownFileSource = ":own"
	// Without a sign that a folder has changed its episodes are read again after
	// ownFilesRest: a date can move, and another node can have found a file.
	ownFilesRest = 30 * time.Minute
	// Undated episodes are read from all files, so not after every single one.
	ownUndatedRest = 10 * time.Minute
)

type ownEpisodes interface {
	OwnEpisodesAfter(context.Context, []core.LibraryID, time.Time) ([]core.RatingKey, error)
	OwnUndatedEpisodes(context.Context, []core.LibraryID) ([]core.RatingKey, error)
}

// OwnFilesChanged says that the files in the owner's folders have changed. The next
// cycle, within a minute, shows an episode among them, whatever its listed day. It
// isn't woken for that: a first scan changes them many times.
func (s *Service) OwnFilesChanged() { s.ownFilesNew.Store(true) }

// showOwnEpisodes shows the episodes in the owner's folders that still wait for
// their day or for a copy. An episode is shown to everybody or to nobody, so only
// folders count that every viewer may see. What has been shown stays.
func (s *Service) showOwnEpisodes(ctx context.Context) error {
	c, ok := s.d.Catalog.(ownEpisodes)
	if !ok || !s.hasLocalFiles || s.d.OpenFolders == nil {
		return nil
	}
	input := s.discoverySnapshot()
	changed := s.ownFilesNew.Swap(false)
	var keys []core.RatingKey
	if changed || !input.now.Before(s.ownFilesDue) {
		after := input.now
		if input.episodeGateCutoff.Before(after) {
			after = input.episodeGateCutoff
		}
		folders, err := s.d.OpenFolders(ctx)
		if err != nil {
			s.ownFilesNew.Store(true)
			return err
		}
		found, err := c.OwnEpisodesAfter(ctx, folders, after)
		if err != nil {
			s.ownFilesNew.Store(true)
			return err
		}
		keys, s.ownFilesDue = found, input.now.Add(ownFilesRest)
		s.ownUndatedNew = s.ownUndatedNew || changed || s.ownUndatedDue.IsZero()
	}
	if s.ownUndatedNew && !input.now.Before(s.ownUndatedDue) {
		folders, err := s.d.OpenFolders(ctx)
		if err != nil {
			return err
		}
		found, err := c.OwnUndatedEpisodes(ctx, folders)
		if err != nil {
			return err
		}
		keys, s.ownUndatedNew, s.ownUndatedDue = append(keys, found...), false, input.now.Add(ownUndatedRest)
	}
	open := s.visibleGateKeys(ctx, input.gatePolicy, keys)
	waiting := keys[:0]
	for _, key := range keys {
		if !open[key] {
			waiting = append(waiting, key)
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	// Whatever is listed for later is out from now on.
	if err := s.recordPlayableEpisodes(ctx, waiting, input.now); err != nil {
		return err
	}
	if !s.hasGateTable || input.gatePolicy == "" {
		return nil
	}
	tx, finish, err := s.beginPolicyWrite(ctx, input.gatePolicy)
	if err != nil {
		return err
	}
	defer finish()
	openings := make([]gateOpening, len(waiting))
	for i, key := range waiting {
		openings[i] = gateOpening{key: key, source: ownFileSource}
	}
	if _, err := insertGateBatch(ctx, tx, input.gatePolicy, openings, input.now.Unix()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.gateChanged()
	return nil
}

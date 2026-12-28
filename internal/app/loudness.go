package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/loudness"
)

// buildLoudness answers the stored loudness of music to every frontend. Nothing is
// measured any more.
func (a *App) buildLoudness() {
	if a == nil || a.db == nil {
		return
	}
	opts := loudness.Options{DB: a.db, Logger: a.log.With("component", "loudness")}
	if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil {
		items := a.pluginsRT.pluginitems
		opts.AlbumOf = func(ctx context.Context, key core.RatingKey) (core.RatingKey, []core.RatingKey, bool) {
			it, _, err := items.GetByKey(ctx, key)
			if err != nil || it.ParentID == "" {
				return 0, nil, false
			}
			parentRef := core.NewItemRef(it.Ref.Plugin(), it.Ref.Kind(), it.ParentID)
			parent, libraryID, err := items.GetByRef(ctx, parentRef)
			if err != nil {
				return 0, nil, false
			}
			children, more, err := items.StoredChildrenAfter(ctx, libraryID, parentRef, core.KindItem{}, 200, true)
			if err != nil || more {
				return 0, nil, false // an album too large to be one album
			}
			var tracks []core.RatingKey
			for _, c := range children {
				if c.Playable && c.Level == it.Level && c.Unavailable == nil {
					tracks = append(tracks, c.Key)
				}
			}
			return parent.Key, tracks, len(tracks) > 0
		}
	}
	a.loudness = loudness.New(opts)
}

// frontendLoudness is the loudness reader frontends see; nil when off.
func (a *App) frontendLoudness() frontend.LoudnessReader {
	if a == nil || a.loudness == nil {
		return nil
	}
	return a.loudness
}

// frontendSkipMarkers exposes the local-only marker reader to frontends.
func (a *App) frontendSkipMarkers() frontend.CachedMarkerRanges {
	if a == nil || a.markers == nil {
		return nil
	}
	return a.markers
}

// historyPlays reads a viewer's completed plugin plays for recaps.
func (a *App) historyPlays() func(context.Context, int64, time.Time, time.Time, int) ([]core.HistoryPlay, error) {
	if a == nil || a.state == nil {
		return nil
	}
	return a.state.PluginHistoryPlays
}

type recordingPrefs struct{ a *App }

func (a *App) recordingPrefs() recordingPrefs { return recordingPrefs{a: a} }

func (p recordingPrefs) get(ctx context.Context, uid int64, lib core.LibraryID, recs []string) (map[string]core.RatingKey, error) {
	if p.a.state == nil {
		return nil, core.ErrNotAvailable
	}
	return p.a.state.RecordingPreferences(ctx, uid, lib, recs)
}

func (p recordingPrefs) set(ctx context.Context, uid int64, lib core.LibraryID, rec string, preferred core.RatingKey, hide []core.RatingKey) error {
	if p.a.state == nil {
		return core.ErrNotAvailable
	}
	return p.a.state.SetRecordingPreference(ctx, uid, lib, rec, preferred, hide)
}

func (p recordingPrefs) hidden(ctx context.Context, uid int64) ([]core.RatingKey, error) {
	if p.a.state == nil {
		return nil, nil
	}
	return p.a.state.HiddenRecordingCopies(ctx, uid)
}

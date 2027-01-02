package app

import (
	"context"
	"database/sql"
	"slices"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

type surfacePreferences struct {
	*identity.Preferences
	app *App
}

// updateTrackRules runs update on the viewer's effective track settings. An
// inherited audio list stays inherited unless update replaces it.
func updateTrackRules(rules *trackprefs.Rules, inherited trackprefs.Rules, update frontend.SubtitlePreferenceUpdate) {
	audio, subtitles := rules.AudioLanguages, rules.SubtitleLanguages
	if len(audio) == 0 {
		audio = inherited.AudioLanguages
	}
	if len(subtitles) == 0 {
		subtitles = inherited.SubtitleLanguages
	}
	prefs := frontend.TrackPreferences{AudioLanguages: audio, PreferOriginal: rules.PreferOriginal, SubtitleLanguages: subtitles, SubtitleMode: rules.SubtitleMode}
	update(&prefs)
	if !slices.Equal(prefs.AudioLanguages, audio) {
		rules.AudioLanguages = prefs.AudioLanguages
	}
	rules.PreferOriginal = prefs.PreferOriginal
	rules.SubtitleLanguages = prefs.SubtitleLanguages
	rules.SubtitleMode = prefs.SubtitleMode
}

func (s surfacePreferences) UpdateWithSubtitles(ctx context.Context, viewer *frontend.Viewer, client, key string, home frontend.PreferenceUpdate, subtitle frontend.SubtitlePreferenceUpdate) error {
	if err := (surfaceTrackPreferences{app: s.app}).active(ctx, viewer); err != nil {
		return err
	}
	updateRules, err := s.app.trackprefs.PrepareViewerRulesUpdate(ctx, viewer.ID, func(rules *trackprefs.Rules, inherited trackprefs.Rules) {
		updateTrackRules(rules, inherited, subtitle)
	})
	if err != nil {
		return err
	}
	var languagesChanged bool
	err = s.UpdateInTransaction(ctx, viewer, client, key, home, func(tx *sql.Tx) error {
		rules, err := updateRules(tx)
		if err != nil {
			return err
		}
		languagesChanged, err = s.app.users.UpdateViewerLanguagesInTransaction(ctx, tx, viewer.ID, rules.AudioLanguages, rules.SubtitleLanguages)
		return err
	})
	if err != nil {
		return err
	}
	s.app.trackprefs.ViewerRulesCommitted()
	if languagesChanged {
		s.app.users.ViewerLanguagesCommitted(ctx)
	}
	return nil
}

var _ frontend.PreferencesWithSubtitles = surfacePreferences{}

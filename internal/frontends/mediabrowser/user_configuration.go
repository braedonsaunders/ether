package mediabrowser

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A nil field was omitted. An empty list, empty language, or false flag
// explicitly replaces the previously saved value.
type userConfigurationPatch struct {
	orderedViews, latestItemsExcludes, myMediaExcludes *[]string
	hidePlayedInLatest                                 *bool
	subtitleMode                                       *string
	subtitleLanguages                                  []string
	audio                                              *audioLanguageChoice
	// The viewer's app settings (see app_settings.go). skipIntro is a
	// skip mode from Emby's IntroSkipMode, or "" when none was sent.
	nextEpisodeAutoPlay *bool
	skipIntro           string
}

func parseUserConfiguration(object map[string]any) (userConfigurationPatch, error) {
	var patch userConfigurationPatch
	for key, dest := range map[string]**[]string{
		"OrderedViews": &patch.orderedViews, "LatestItemsExcludes": &patch.latestItemsExcludes, "MyMediaExcludes": &patch.myMediaExcludes,
	} {
		raw, present := object[key]
		if !present {
			continue
		}
		items, ok := raw.([]any)
		if !ok {
			return patch, frontend.ErrInvalidPreferences
		}
		list := make([]string, 0, len(items))
		for _, item := range items {
			text, ok := item.(string)
			if !ok || len(text) > 128 {
				return patch, frontend.ErrInvalidPreferences
			}
			list = append(list, text)
		}
		*dest = &list
	}
	if raw, present := object["HidePlayedInLatest"]; present {
		value, ok := raw.(bool)
		if !ok {
			return patch, frontend.ErrInvalidPreferences
		}
		patch.hidePlayedInLatest = &value
	}

	if raw, present := object["SubtitleMode"]; present {
		text, ok := raw.(string)
		value, known := etherSubtitleMode(text)
		if !ok || !known {
			return patch, errBadSubtitle
		}
		patch.subtitleMode = &value
	}
	if raw, present := object["SubtitleLanguagePreference"]; present {
		text, ok := raw.(string)
		if !ok {
			return patch, errBadSubtitle
		}
		languages, err := parseSubtitleLanguages(text)
		if err != nil {
			return patch, err
		}
		patch.subtitleLanguages = languages
	}
	if raw, present := object["AudioLanguagePreference"]; present {
		// Clients send null for a viewer without a preference.
		text, ok := raw.(string)
		if !ok && raw != nil {
			return patch, errBadAudioLanguage
		}
		choice, err := parseAudioLanguageChoice(text)
		if err != nil {
			return patch, err
		}
		patch.audio = &choice
	}
	// Lenient: a client that sends something else for these keeps saving
	// the rest of its configuration.
	if value, ok := object["EnableNextEpisodeAutoPlay"].(bool); ok {
		patch.nextEpisodeAutoPlay = &value
	}
	if value, ok := object["IntroSkipMode"].(string); ok {
		patch.skipIntro = appSkipMode(value)
	}
	return patch, nil
}

func (p userConfigurationPatch) hasApp() bool {
	return p.nextEpisodeAutoPlay != nil || p.skipIntro != ""
}

func (p userConfigurationPatch) hasHome() bool {
	return p.orderedViews != nil || p.latestItemsExcludes != nil || p.myMediaExcludes != nil || p.hidePlayedInLatest != nil
}

func (p userConfigurationPatch) hasSubtitle() bool {
	return p.subtitleMode != nil || p.subtitleLanguages != nil
}

func (p userConfigurationPatch) hasTracks() bool {
	return p.hasSubtitle() || p.audio != nil
}

func (p userConfigurationPatch) updateTracks(protocol frontend.Protocol) frontend.SubtitlePreferenceUpdate {
	return func(prefs *frontend.TrackPreferences) {
		p.updateSubtitle(prefs)
		if p.audio != nil {
			p.audio.apply(protocol, prefs)
		}
	}
}

func (p userConfigurationPatch) updateSubtitle(prefs *frontend.TrackPreferences) {
	if p.subtitleMode != nil {
		prefs.SubtitleMode = *p.subtitleMode
	}
	if p.subtitleLanguages == nil {
		return
	}
	// A single-slot client echoing the first language keeps the full list,
	// and the region the three-letter code cannot carry.
	current := prefs.SubtitleLanguages
	if len(p.subtitleLanguages) == 1 && len(current) > 0 && strings.EqualFold(cultureCode(p.subtitleLanguages[0]), cultureCode(current[0])) {
		return
	}
	prefs.SubtitleLanguages = p.subtitleLanguages
}

func (p userConfigurationPatch) updateHome(current json.RawMessage) (json.RawMessage, error) {
	saved := make(map[string]any)
	if current != nil {
		dec := json.NewDecoder(bytes.NewReader(current))
		dec.UseNumber()
		if !json.Valid(current) || dec.Decode(&saved) != nil || saved == nil {
			return nil, frontend.ErrInvalidPreferences
		}
	}
	if p.orderedViews != nil {
		saved["OrderedViews"] = *p.orderedViews
	}
	if p.latestItemsExcludes != nil {
		saved["LatestItemsExcludes"] = *p.latestItemsExcludes
	}
	if p.myMediaExcludes != nil {
		saved["MyMediaExcludes"] = *p.myMediaExcludes
	}
	if p.hidePlayedInLatest != nil {
		saved["HidePlayedInLatest"] = *p.hidePlayedInLatest
	}
	return json.Marshal(saved)
}

func (i *instance) saveUserConfiguration(w http.ResponseWriter, r *http.Request) {
	v, _, err := i.viewer(r)
	if err != nil || v == nil {
		if errors.Is(err, errViewerScope) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var object map[string]any
	if decode(r, &object) != nil || object == nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	patch, err := parseUserConfiguration(object)
	if err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	if err = i.updateUserConfiguration(r, v, patch); err != nil {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (i *instance) updateUserConfiguration(r *http.Request, v *frontend.Viewer, patch userConfigurationPatch) error {
	ctx := r.Context()
	if err := i.saveAppSettings(ctx, v, patch); err != nil {
		return err
	}
	switch {
	case patch.hasHome() && patch.hasTracks():
		prefs, ok := i.host.Preferences.(frontend.PreferencesWithSubtitles)
		if !ok {
			return frontend.ErrNotAvailable
		}
		return prefs.UpdateWithSubtitles(ctx, v, userConfigClient, userConfigKey, patch.updateHome, patch.updateTracks(i.protocol))
	case patch.hasHome():
		prefs, ok := i.host.Preferences.(frontend.UpdatingPreferences)
		if !ok {
			return frontend.ErrNotAvailable
		}
		return prefs.Update(ctx, v, userConfigClient, userConfigKey, patch.updateHome)
	case patch.audio != nil:
		prefs, ok := i.host.TrackPreferences.(frontend.UpdatingTrackPreferences)
		if !ok {
			return frontend.ErrNotAvailable
		}
		return prefs.UpdateTracks(ctx, v, patch.updateTracks(i.protocol))
	case patch.hasSubtitle():
		if i.host.TrackPreferences == nil {
			return frontend.ErrNotAvailable
		}
		prefs, err := i.host.TrackPreferences.Get(ctx, v)
		if err != nil {
			return err
		}
		patch.updateSubtitle(&prefs)
		return i.host.TrackPreferences.SetSubtitle(ctx, v, prefs.SubtitleLanguages, prefs.SubtitleMode)
	default:
		return nil
	}
}

package mediabrowser

import (
	"errors"
	"strings"

	"golang.org/x/text/language"

	"github.com/braedonsaunders/ether/internal/frontend"
	wirelanguage "github.com/braedonsaunders/ether/internal/frontend/kit/language"
)

var errBadAudioLanguage = errors.New("bad audio language preference")

// originalLanguage is the audio choice Jellyfin offers for a title's own
// language. Emby has no such choice.
const originalLanguage = "OriginalLanguage"

// cultureCode is the three-letter code /Localization/Cultures lists for lang.
// Clients select a saved language by comparing it with that list, so any
// other spelling shows an empty picker. An unknown language is unchanged.
func cultureCode(lang string) string {
	primary := wirelanguage.Base(lang)
	if primary == "" {
		return lang
	}
	base, confidence := language.Make(primary).Base()
	if code := base.ISO3(); confidence != language.No && code != "" && code != "und" {
		return code
	}
	return lang
}

// audioLanguagePreference is the one audio language a client can show, empty
// when the viewer has none.
func audioLanguagePreference(protocol frontend.Protocol, prefs frontend.TrackPreferences) string {
	if prefs.PreferOriginal && protocol == "jellyfin" {
		return originalLanguage
	}
	if len(prefs.AudioLanguages) == 0 {
		return ""
	}
	return cultureCode(prefs.AudioLanguages[0])
}

// audioLanguageChoice is a posted AudioLanguagePreference.
type audioLanguageChoice struct {
	original  bool
	languages []string
}

func parseAudioLanguageChoice(posted string) (audioLanguageChoice, error) {
	posted = strings.TrimSpace(posted)
	if strings.EqualFold(posted, originalLanguage) {
		return audioLanguageChoice{original: true}, nil
	}
	languages, err := parseSubtitleLanguages(posted)
	if err != nil {
		return audioLanguageChoice{}, errBadAudioLanguage
	}
	return audioLanguageChoice{languages: languages}, nil
}

// apply changes prefs only when the choice differs from what the client was
// shown. Clients post the whole configuration when any setting is saved, and
// an echo must not drop further languages the client cannot show.
func (c audioLanguageChoice) apply(protocol frontend.Protocol, prefs *frontend.TrackPreferences) {
	posted := ""
	switch {
	case c.original:
		posted = originalLanguage
	case len(c.languages) == 1:
		posted = cultureCode(c.languages[0])
	}
	if len(c.languages) < 2 && strings.EqualFold(posted, audioLanguagePreference(protocol, *prefs)) {
		return
	}
	prefs.PreferOriginal = c.original
	if !c.original {
		prefs.AudioLanguages = c.languages
	}
}

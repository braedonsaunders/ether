package mediabrowser

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestCultureCodeMatchesTheLanguagePicker(t *testing.T) {
	listed := map[string]bool{}
	for _, c := range cultureList() {
		listed[c.ThreeLetterISOLanguageName] = true
	}
	for in, want := range map[string]string{"de": "deu", "ger": "deu", "deu": "deu", "fr": "fra", "en-US": "eng", "pt-BR": "por", "ja": "jpn"} {
		if got := cultureCode(in); got != want || !listed[got] {
			t.Errorf("cultureCode(%q) = %q, want %q from the picker", in, got, want)
		}
	}
	if got := cultureCode("something"); got != "something" {
		t.Errorf("unknown language became %q", got)
	}
}

func TestAudioLanguageChoice(t *testing.T) {
	for name, tc := range map[string]struct {
		protocol frontend.Protocol
		posted   string
		from     frontend.TrackPreferences
		want     []string
		original bool
		shown    string
	}{
		"new language":            {"jellyfin", "deu", frontend.TrackPreferences{}, []string{"deu"}, false, "deu"},
		"another language":        {"emby", "deu", frontend.TrackPreferences{AudioLanguages: []string{"en"}}, []string{"deu"}, false, "deu"},
		"echo keeps the list":     {"jellyfin", "eng", frontend.TrackPreferences{AudioLanguages: []string{"en", "de"}}, []string{"en", "de"}, false, "eng"},
		"echo keeps the region":   {"jellyfin", "por", frontend.TrackPreferences{AudioLanguages: []string{"pt-BR"}}, []string{"pt-BR"}, false, "por"},
		"any language":            {"jellyfin", "", frontend.TrackPreferences{AudioLanguages: []string{"de"}}, []string{}, false, ""},
		"original language":       {"jellyfin", "OriginalLanguage", frontend.TrackPreferences{AudioLanguages: []string{"de"}}, []string{"de"}, true, "OriginalLanguage"},
		"leaves original":         {"jellyfin", "deu", frontend.TrackPreferences{AudioLanguages: []string{"de"}, PreferOriginal: true}, []string{"deu"}, false, "deu"},
		"Emby can't see original": {"emby", "deu", frontend.TrackPreferences{AudioLanguages: []string{"de"}, PreferOriginal: true}, []string{"de"}, true, "deu"},
	} {
		choice, err := parseAudioLanguageChoice(tc.posted)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		prefs := tc.from
		choice.apply(tc.protocol, &prefs)
		if !slices.Equal(prefs.AudioLanguages, tc.want) || prefs.PreferOriginal != tc.original {
			t.Errorf("%s: %+v, want %v original=%v", name, prefs, tc.want, tc.original)
		}
		if got := audioLanguagePreference(tc.protocol, prefs); got != tc.shown {
			t.Errorf("%s: shows %q, want %q", name, got, tc.shown)
		}
	}
	if _, err := parseUserConfiguration(map[string]any{"AudioLanguagePreference": 7.0}); err == nil {
		t.Error("a number was accepted as a language")
	}
	if patch, err := parseUserConfiguration(map[string]any{"AudioLanguagePreference": nil}); err != nil || patch.audio == nil {
		t.Errorf("null language: %+v %v", patch, err)
	}
}

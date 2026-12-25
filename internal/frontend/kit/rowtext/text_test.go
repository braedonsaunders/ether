package rowtext

import (
	"testing"
	"time"
)

func TestLocaleUsesSupportedPreferences(t *testing.T) {
	for _, test := range []struct {
		preferences []string
		want        string
	}{
		{[]string{"ar-EG", "de-AT;q=0.7, fr;q=0.9"}, "fr"},
		{[]string{"pt-PT"}, "pt-BR"},
		{[]string{"nn-NO"}, "nb"},
		{[]string{"zh-Hant"}, "zh-TW"},
		{[]string{"zh-CN"}, "zh-CN"},
		{[]string{"en;q=0, *"}, "en"},
	} {
		if got := Locale(test.preferences...); got != test.want {
			t.Errorf("Locale(%q) = %q, want %q", test.preferences, got, test.want)
		}
	}
}

func TestRowCatalogueCoverage(t *testing.T) {
	for _, locale := range supported {
		for _, message := range messages {
			if got := lookup(locale, message.Source); got == "" {
				t.Errorf("%s: missing %q", locale, message.Source)
			}
		}
	}
	if got := Template("Top Rated {genre}", "genre", "Crime").Render("de", "Top-Rated Crime Films"); got != "Bestbewertet: Krimi" {
		t.Errorf("localized genre row = %q", got)
	}
}

func TestEventTime(t *testing.T) {
	zone := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 22, 21, 0, 0, 0, zone)
	for _, tc := range []struct {
		start, lang, want string
	}{
		{"2026-12-23T03:30:00Z", "en", "Today 10:30 PM"},
		{"2026-12-23T05:30:00Z", "en", "Tomorrow 12:30 AM"},
		{"2026-12-27T18:00:00Z", "en", "Sunday 1:00 PM"},
		{"2026-12-29T18:00:00Z", "en", "Dec 29 1:00 PM"},
		{"2026-12-31T18:00:00Z", "de", "31/12 13:00"},
	} {
		start, err := time.Parse(time.RFC3339, tc.start)
		if err != nil {
			t.Fatal(err)
		}
		if got := EventTime(start, now, tc.lang); got != tc.want {
			t.Errorf("EventTime(%s, %s) = %q, want %q", tc.start, tc.lang, got, tc.want)
		}
	}
}

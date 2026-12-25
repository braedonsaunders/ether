package rowtext

import "testing"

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

// "Action" and "History" are also console labels (the audit log's column, the
// play history). A row names the genre from its own entry and leaves the
// console's word alone.
func TestRowNamesGenreApartFromConsoleLabel(t *testing.T) {
	for _, test := range []struct {
		message *Message
		locale  string
		want    string
	}{
		{Template("Top Rated {genre}", "genre", "Action"), "pl", "Najwyżej oceniane: Akcja"},
		{Template("Top Rated {genre}", "genre", "Action"), "de", "Bestbewertet: Action"},
		{Template("Acclaimed {genre}", "genre", "History"), "de", "Von Kritikern gelobt: Historie"},
		{Template("New This Week in {genre}", "genre", "Family"), "pl", "Nowości w tym tygodniu: Familijny"},
		{Template("{genre} · {theme}", "genre", "Adventure", "theme", "Action"), "pl", "Przygodowy · Akcja"},
		{Template("{genre} · {theme}", "genre", "Action", "theme", "heist"), "sv", "Action · heist"},
		// A genre without an entry of its own still reads the plain word.
		{Template("Top Rated {genre}", "genre", "Anime"), "pl", "Najwyżej oceniane: Anime"},
	} {
		if got := test.message.Render(test.locale, "fallback"); got != test.want {
			t.Errorf("%s: %q with %v = %q, want %q", test.locale, test.message.Source, test.message.Args, got, test.want)
		}
	}
	for _, test := range []struct{ locale, source, want string }{
		{"pl", "Action", "Działanie"},
		{"pl", "History", "Historia"},
		{"de", "Action", "Aktion"},
		{"de", "History", "Verlauf"},
		{"sv", "Action", "Åtgärd"},
	} {
		if got := lookup(test.locale, test.source); got != test.want {
			t.Errorf("%s: console label %q = %q, want %q", test.locale, test.source, got, test.want)
		}
		if got := Label(test.source).Render(test.locale, test.source); got != test.want {
			t.Errorf("%s: row titled %q = %q, want %q", test.locale, test.source, got, test.want)
		}
	}
}

package selection

import "testing"

func TestPickTakesTheLogoOfTheViewersCountryFirst(t *testing.T) {
	type logo struct{ path, lang, country string }
	fr, ca, ko := logo{"/fr", "fr", "FR"}, logo{"/ca", "fr", "CA"}, logo{"/ko", "ko", "KR"}
	bare, none := logo{"/bare", "fr", ""}, logo{"/none", "", ""}
	for _, c := range []struct {
		name, locale, original, canonical string
		logos                             []logo
		want                              string
	}{
		{"France before Canada", "fr-FR", "ko", "/en", []logo{ca, ko, fr}, "/fr"},
		{"fr alone means France", "fr", "ko", "", []logo{ca, fr}, "/fr"},
		{"a Canadian viewer gets Canada", "fr-CA", "en", "", []logo{fr, ca}, "/ca"},
		{"an unknown country stays where it was", "fr-FR", "en", "", []logo{bare, ca}, "/bare"},
		{"the viewer's language from elsewhere before another language", "fr-FR", "ko", "", []logo{ko, none, ca}, "/ca"},
	} {
		pref := New(c.locale, c.original)
		got, _ := Pick(pref, c.logos, "", c.canonical, func(l logo) (string, string, int) {
			if l.country != "" && pref.SameRegion(l.country) {
				return l.path, l.lang, 1
			}
			return l.path, l.lang, 0
		})
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

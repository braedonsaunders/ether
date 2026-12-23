package selection

import "testing"

func TestPickLogoPrefersTheViewersCountryThenTheOriginal(t *testing.T) {
	type logo struct{ path, lang, country string }
	fr, ca, ko, en := logo{"/fr", "fr", "FR"}, logo{"/ca", "fr", "CA"}, logo{"/ko", "ko", "KR"}, logo{"/en", "en", "US"}
	bare, none := logo{"/bare", "fr", ""}, logo{"/none", "", ""}
	for _, c := range []struct {
		name, locale, original, canonical string
		logos                             []logo
		want                              string
	}{
		{"France before Canada", "fr-FR", "ko", "/en", []logo{ca, ko, fr}, "/fr"},
		{"fr alone means France", "fr", "ko", "", []logo{ca, fr}, "/fr"},
		{"original rather than Canada", "fr-FR", "ko", "", []logo{ca, none, ko}, "/ko"},
		{"original rather than a stored English logo", "fr-FR", "ko", "/en", []logo{ko}, "/ko"},
		{"Canada alone is not used", "fr-FR", "en", "/en", []logo{ca}, "/en"},
		{"a stored Canadian logo is dropped", "fr-FR", "en", "/ca", []logo{ca, en}, "/en"},
		{"and leaves no logo when nothing else exists", "fr-FR", "en", "/ca", []logo{ca}, ""},
		{"no country counts as the viewer's", "fr-FR", "en", "", []logo{ca, bare}, "/bare"},
		{"a Quebec film keeps its own logo", "fr-FR", "fr", "", []logo{ca}, "/ca"},
		{"a Canadian viewer gets Canada", "fr-CA", "en", "", []logo{fr, ca}, "/ca"},
	} {
		got := PickLogo(New(c.locale, c.original), c.logos, c.canonical, func(l logo) (string, string, string) { return l.path, l.lang, l.country })
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

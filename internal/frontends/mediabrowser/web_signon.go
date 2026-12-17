package mediabrowser

import (
	"bytes"
	"fmt"
	"html"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// loginHintSSO offers single sign-on on the Jellyfin login screen, which
// renders the hint as Markdown. %[1]s is the owner's button name and %[2]s
// the viewer portal link. Same language order as loginHintLanguages.
var loginHintSSO = [...]string{
	"Or [sign in with %[1]s](%[2]s).",
	"Nebo se [přihlaste přes %[1]s](%[2]s).",
	"Eller [log ind med %[1]s](%[2]s).",
	"Oder [mit %[1]s anmelden](%[2]s).",
	"O [inicia sesión con %[1]s](%[2]s).",
	"Tai [kirjaudu palvelulla %[1]s](%[2]s).",
	"Ou [connectez-vous avec %[1]s](%[2]s).",
	"Oppure [accedi con %[1]s](%[2]s).",
	"または [%[1]s でサインイン](%[2]s)。",
	"또는 [%[1]s(으)로 로그인](%[2]s)하세요.",
	"Eller [logg inn med %[1]s](%[2]s).",
	"Of [log in met %[1]s](%[2]s).",
	"Albo [zaloguj się przez %[1]s](%[2]s).",
	"Ou [entre com %[1]s](%[2]s).",
	"Или [войдите через %[1]s](%[2]s).",
	"Eller [logga in med %[1]s](%[2]s).",
	"Ya da [%[1]s ile oturum açın](%[2]s).",
	"Або [увійдіть через %[1]s](%[2]s).",
	"或者[使用 %[1]s 登录](%[2]s)。",
	"或者[使用 %[1]s 登入](%[2]s)。",
}

// singleSignOn returns the button name and the viewer portal address that
// signs a person in with the owner's provider and then opens Jellyfin Web.
func (i *instance) singleSignOn(r *http.Request) (name, link string) {
	if i.protocol != "jellyfin" {
		return "", ""
	}
	name, link, _ = frontend.SingleSignOnLink(i.host, r, "jellyfin")
	name = markdownText(name)
	if name == "" || strings.ContainsAny(link, " ()<>[]\"'\n") {
		return "", ""
	}
	return name, link
}

// ssoHint is the login screen's "Sign in with …" link. It is only ever a
// link: apps and TVs that show this screen keep Quick Connect and passwords.
func (i *instance) ssoHint(r *http.Request, locale int) string {
	name, link := i.singleSignOn(r)
	if link == "" {
		return ""
	}
	return fmt.Sprintf(loginHintSSO[locale], name, link)
}

// webSignOn returns where this Jellyfin Web page load signs in by itself:
// the viewer portal's single sign-on, when the owner turned on automatic
// sign-in and the request is a person opening the page in an ordinary
// browser. Apps that wrap Jellyfin Web (the Android and iOS apps, desktop
// players, TVs) and ?local=1 get the normal login screen.
func (i *instance) webSignOn(r *http.Request) string {
	if i.protocol != "jellyfin" {
		return ""
	}
	return frontend.AutoSignOnLink(i.host, r, "jellyfin")
}

// withWebSignOn marks the served Jellyfin Web page for the extras script,
// which leaves for link only when this browser has no saved sign-in.
func withWebSignOn(page []byte, link string) []byte {
	lower := bytes.ToLower(page)
	i := bytes.Index(lower, []byte("</head>"))
	if i < 0 {
		return page
	}
	tag := `<meta name="ether-sso" content="` + html.EscapeString(link) + `">`
	out := make([]byte, 0, len(page)+len(tag))
	out = append(out, page[:i]...)
	out = append(out, tag...)
	return append(out, page[i:]...)
}

// markdownText keeps a name from adding Markdown or HTML to the hint.
func markdownText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r < ' ', strings.ContainsRune("[]()<>*_`\\#!|~", r):
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

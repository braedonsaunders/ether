package webfolder

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		raw, user, password string
		url                 string
		login               bool
		err                 error
	}{
		{raw: "http://nas:9999/dav/", url: "http://nas:9999/dav"},
		{raw: " https://drive.example/remote.php/dav/files/me ", url: "https://drive.example/remote.php/dav/files/me"},
		{raw: "http://192.168.1.5:8080", user: "me", password: "secret", url: "http://192.168.1.5:8080", login: true},
		{raw: "http://me:s%2Fcret@nas/films", err: ErrLoginInAddress},
		{raw: "http://me@nas/films", user: "me", password: "x", err: ErrLoginInAddress},
		{raw: "http://100.64.1.2/dav", user: "me", url: "http://100.64.1.2/dav", login: true},
		{raw: "https://93.184.216.34/dav", user: "me", password: "x", url: "https://93.184.216.34/dav", login: true},
		{raw: "http://93.184.216.34/dav", url: "http://93.184.216.34/dav"},
		{raw: "http://93.184.216.34/dav", user: "me", password: "x", err: ErrOpenLogin},
		{raw: "http://nas/a%2Fb/", url: "http://nas/a%2Fb"},
		{raw: "", err: ErrInvalid},
		{raw: "nas:9999", err: ErrInvalid},
		{raw: "ftp://nas/films", err: ErrInvalid},
		{raw: "http:///films", err: ErrInvalid},
		{raw: "http://nas/films?token=x", err: ErrInvalid},
		{raw: "http://nas/films#x", err: ErrInvalid},
		{raw: "http://ether:8080/x/arr-download/", err: ErrInvalid},
		{raw: "http://nas/films", user: "a:b", err: ErrInvalid},
		{raw: "http://nas/films", password: "a\nb", err: ErrInvalid},
		{raw: "http://nas:port/", err: ErrInvalid},
		{raw: "http://me:secret@nas:port/", err: ErrLoginInAddress},
		{raw: "https://sample:123/secret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://me:se/cret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://me:s@se/cret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://me:se/cret@drive.invalid/dav", user: "me", password: "se/cret", err: ErrLoginInAddress},
		{raw: "https://me:se#cret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://me:12?cret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://me:se%cret@drive.invalid/dav", err: ErrLoginInAddress},
		{raw: "https://drive.example/files/me@mail.example", err: ErrLoginInAddress},
		{raw: "https://drive.example/files/me@mail.example", user: "me", password: "x", err: ErrLoginInAddress},
		{raw: "https://sample:123/secret@drive.invalid/dav", user: "me", password: "x", err: ErrLoginInAddress},
		{raw: "https://drive.example/files/me%40mail.example", url: "https://drive.example/files/me%40mail.example"},
		{raw: "https://me@mail.example:x@drive.example/dav", err: ErrLoginInAddress},
	} {
		a, err := Parse(tc.raw, tc.user, tc.password)
		if !errors.Is(err, tc.err) || a.URL() != tc.url || a.HasLogin() != tc.login {
			t.Errorf("%q: %q, login %v, %v", tc.raw, a.URL(), a.HasLogin(), err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: the error shows the login: %v", tc.raw, err)
		}
	}
}

func TestFileEscapesEachPartOnce(t *testing.T) {
	a, err := Parse("http://nas/a%20b/", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{
		"Film (1999)/Film #1 50%?.mkv": "/Film%20%281999%29/Film%20%231%2050%25%3F.mkv",
		"100%25.mkv":                   "/100%2525.mkv",
		"A&B+C.mkv":                    "/A&B+C.mkv",
		"Cafe\u0301.mkv":               "/Cafe%CC%81.mkv",
		"Caf\u00e9.mkv":                "/Caf%C3%A9.mkv",
		"":                             "",
		"../x":                         "",
		"a//b":                         "",
	} {
		if want != "" {
			want = "http://nas/a%20b" + want
		}
		got, ok := a.File(rel)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q, want %q", rel, got, want)
		}
		if ok {
			if req, err := http.NewRequest(http.MethodGet, got, nil); err != nil || req.URL.Path != "/a b/"+rel {
				t.Errorf("%q arrives as %q, %v", rel, req.URL.Path, err)
			}
		}
	}
}

func TestLoginStaysWithItsService(t *testing.T) {
	const password = "hunter2hunter2"
	a, err := Parse("http://nas:9999/dav", "me", password)
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]bool{
		"http://nas:9999/dav/x.mkv":    true,
		"http://NAS:9999/other":        true,
		"https://nas:9999/dav/x.mkv":   false,
		"http://nas/dav/x.mkv":         false,
		"http://nas.example:9999/":     false,
		"http://nas:9999.example/dav/": false,
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			continue
		}
		a.Authorize(req)
		if _, got, _ := req.BasicAuth(); (got == password) != want {
			t.Errorf("%s: login sent %v, want %v", raw, got != "", want)
		}
	}
	other, _ := Parse("http://nas:9999/films", "", "")
	if !other.KeepLogin(a).HasLogin() {
		t.Error("another folder of the service lost the login")
	}
	other, _ = Parse("http://elsewhere:9999/dav", "", "")
	if other.KeepLogin(a).HasLogin() {
		t.Error("the login went to another service")
	}
	back, err := FromSecret(a.Secret())
	if err != nil || back != a {
		t.Errorf("sealed and back: %v, %v", back == a, err)
	}
	body, _ := json.Marshal(struct{ A any }{a})
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "a", a, "in", struct{ A Address }{a}, "p", &a)
	shown := string(body) + log.String() + fmt.Sprintf("%v %+v %#v %s %q %v %+v", a, a, a, a, a, &a, struct{ A Address }{a})
	if strings.Contains(shown, password) || strings.Contains(shown, "/dav") {
		t.Errorf("the address shows itself: %s", shown)
	}
}

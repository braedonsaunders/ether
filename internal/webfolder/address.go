// Package webfolder holds the web address of the service behind a mounted
// library folder, with its login. The login stays in here: it can be put on a
// request of its own service and nowhere else.
package webfolder

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/safefetch"
)

var (
	// ErrInvalid is an address that cannot be used. No error in here repeats
	// what was typed, because a login may be part of it.
	ErrInvalid = errors.New("not a web address of a folder")
	// ErrLoginInAddress is an address with a login in it, or with an @ that may
	// end one.
	ErrLoginInAddress = errors.New("the login belongs in its own fields")
	// ErrOpenLogin is a login that would cross the internet unencrypted.
	ErrOpenLogin = errors.New("a login over http is only for an address in the home network")
)

const maxPart = 2048

// Address is the web address of the folder at the top of a mount. The zero
// value is no address.
type Address struct {
	url            string // no login and no slash at the end
	user, password string
}

// Parse checks an address and a login that the owner typed. A login in the
// address itself is refused, so that it is never kept or shown with it.
func Parse(raw, user, password string) (Address, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if unclearLogin(raw, err) || u != nil && u.User != nil {
		return Address{}, ErrLoginInAddress
	}
	if err != nil || len(raw) > maxPart || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" ||
		u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || ownStream(u) {
		return Address{}, ErrInvalid
	}
	if len(user) > maxPart || len(password) > maxPart || strings.Contains(user, ":") ||
		strings.ContainsFunc(user+password, unicode.IsControl) {
		return Address{}, ErrInvalid
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	// An @ is written %40, so that the address reads the same without its login.
	a := Address{url: strings.ReplaceAll(u.String(), "@", "%40"), user: user, password: password}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && a.HomeOnly() && safefetch.IsPublicIP(ip) {
		return Address{}, ErrOpenLogin
	}
	return a, nil
}

// unclearLogin reports an @ that may end a login with a slash or another sign
// that would have to be escaped. A part of the password would be taken for the
// name of a host or folder then, and shown. An @ of the path is written %40.
func unclearLogin(raw string, err error) bool {
	if err != nil {
		return strings.Contains(raw, "@")
	}
	_, rest, _ := strings.Cut(raw, "://")
	i := strings.IndexAny(rest, "/?#")
	return i >= 0 && strings.Contains(rest[i:], "@")
}

// ownStream is a link that Ether serves itself: a folder there would be read
// from Ether by Ether.
func ownStream(u *url.URL) bool {
	return strings.Contains(path.Clean("/"+u.Path)+"/", "/arr-download/")
}

// Set reports whether there is an address.
func (a Address) Set() bool { return a.url != "" }

// URL is the address without its login.
func (a Address) URL() string { return a.url }

// HasLogin reports whether requests carry a login.
func (a Address) HasLogin() bool { return a.user != "" || a.password != "" }

// HomeOnly reports that the service may only be in the home network or on this
// machine: anywhere else the login could be read on its way.
func (a Address) HomeOnly() bool { return a.HasLogin() && strings.HasPrefix(a.url, "http:") }

// KeepLogin returns a with the login of old if both are the same service.
func (a Address) KeepLogin(old Address) Address {
	if safefetch.SameOrigin(a.url, old.url) {
		a.user, a.password = old.user, old.password
	}
	return a
}

// Authorize puts the login on a request to the service itself.
func (a Address) Authorize(req *http.Request) {
	if a.HasLogin() && safefetch.SameOrigin(a.url, req.URL.String()) {
		req.SetBasicAuth(a.user, a.password)
	}
}

// File is the address of a file, given by its path below the mount's top.
func (a Address) File(rel string) (string, bool) {
	if !a.Set() || rel == "" {
		return "", false
	}
	var b strings.Builder
	b.WriteString(a.url)
	for part := range strings.SplitSeq(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
		b.WriteString("/" + url.PathEscape(part))
	}
	return b.String(), true
}

type record struct {
	URL      string `json:"url"`
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

// Secret is everything there is to know, for sealing only.
func (a Address) Secret() []byte {
	raw, _ := json.Marshal(record{a.url, a.user, a.password})
	return raw
}

// FromSecret is the reverse of Secret.
func FromSecret(raw []byte) (Address, error) {
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Address{}, ErrInvalid
	}
	return Parse(r.URL, r.User, r.Password)
}

// String never shows more than the service's host.
func (a Address) String() string {
	u, err := url.Parse(a.url)
	if err != nil || !a.Set() {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// GoString implements fmt.GoStringer.
func (a Address) GoString() string { return a.String() }

// LogValue implements slog.LogValuer.
func (a Address) LogValue() slog.Value { return slog.StringValue(a.String()) }

// Failure says in one word why a file could not be read from its address. Its
// text can be shown and logged: it holds nothing of the address.
type Failure string

const (
	LoginRefused Failure = "login"       // 401 or 403
	NotFound     Failure = "not_found"   // no such file there
	NoRanges     Failure = "no_ranges"   // the service only sends whole files
	OpenLogin    Failure = "open_login"  // http with a login, and not at home
	NotAllowed   Failure = "not_allowed" // an address that Ether never asks
	NoAnswer     Failure = "no_answer"   // unreachable, or too slow
	Broken       Failure = "broken"      // any other answer
	Different    Failure = "different"   // another size, or other bytes
	Changed      Failure = "changed"     // the setting is another one by now
)

func (f Failure) Error() string { return "web address of the folder: " + string(f) }

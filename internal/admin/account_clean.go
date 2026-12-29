package admin

import (
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/braedonsaunders/ether/internal/config"
)

// maxAccountName bounds a stored name, in bytes.
const maxAccountName = 255

var (
	accountSite = regexp.MustCompile(`(?i)[\[({]?\s*www\.[^\s\])}]+\s*[\])}]?`)
	// A link needs no scheme: a host followed by a path is one.
	accountLink = regexp.MustCompile(`(?i):/|^//|\\\\|magnet:|\burn:|\bbt(ih|mh)\b|[?&][^\s=&]+=|[a-z0-9-]\.[a-z]{2,}(:\d+)?/|:\d{2,5}/|/announce\b`)
	accountKey  = regexp.MustCompile(`(?i)(key|pass|passwd|password|token|secret|auth|authorization|bearer|sig|signature|uid|tr|xt)\s*[=:]|\bbearer\s|[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|\b[0-9a-f]{16,}\b`)
	accountRun  = regexp.MustCompile(`[A-Za-z0-9+/=]{20,}`)
)

// cleanAccountRow is what a backup keeps of a row, read from an account or
// from an uploaded file alike. The hash must be valid.
func cleanAccountRow(r accountRow) accountRow {
	out := accountRow{Hash: strings.ToLower(r.Hash), Size: max(r.Size, 0), Private: r.Private}
	out.Filename = cleanAccountName(r.Filename, out.Hash)
	if y := r.Added.UTC().Year(); y >= 1970 && y <= 9999 {
		out.Added = r.Added.UTC()
	}
	if slices.Contains(config.DebridKinds, r.Provider) {
		out.Provider = r.Provider
	}
	return out
}

// cleanAccountName returns name when no reading of it, decoded as often as
// it goes, holds a link, a tracker or something that may be a key, and the
// hash otherwise. A name is only a label: losing one costs nothing.
func cleanAccountName(name, hash string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.In(r, unicode.Cf), r == utf8.RuneError:
			return -1
		}
		return r
	}, norm.NFKC.String(strings.ToValidUTF8(name, ""))))
	name = strings.Trim(accountSite.ReplaceAllString(name, " "), " -_")
	text := name
	for range 8 {
		if accountSecret(text, hash) {
			return hash
		}
		next := decodeAccountName(text)
		if next == text {
			if len(name) > maxAccountName {
				name = strings.TrimSpace(strings.ToValidUTF8(name[:maxAccountName], ""))
			}
			if name == "" {
				return hash
			}
			return name
		}
		text = next
	}
	return hash // encoded too often to be read
}

var accountEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}|\\x[0-9A-Fa-f]{2}|\\u[0-9A-Fa-f]{4}`)

// decodeAccountName undoes one layer: percent, HTML and backslash escapes,
// wherever they stand (a stray percent sign does not hide the others).
func decodeAccountName(s string) string {
	s = accountEscape.ReplaceAllStringFunc(s, func(e string) string {
		if e[0] == '%' {
			if out, err := url.PathUnescape(e); err == nil {
				return out
			}
			return e
		}
		var r rune
		for _, c := range strings.ToLower(e[2:]) {
			r = r<<4 | rune(strings.IndexRune("0123456789abcdef", c))
		}
		return string(r)
	})
	return norm.NFKC.String(html.UnescapeString(s))
}

func accountSecret(s, hash string) bool {
	joined := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return -1
		}
		return r
	}, s)
	for _, text := range []string{s, joined} {
		if accountLink.MatchString(text) || accountKey.MatchString(strings.ReplaceAll(strings.ToLower(text), hash, "")) {
			return true
		}
	}
	for _, run := range accountRun.FindAllString(s, -1) {
		if !strings.EqualFold(run, hash) && (len(run) >= 32 || strings.ContainsAny(run, "0123456789")) {
			return true
		}
	}
	return false
}

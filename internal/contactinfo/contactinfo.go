// Package contactinfo validates optional contact details: the server
// owner's (config server.contact, shown to viewers on the portal) and each
// viewer's own (private to the owner, stored in viewer_contact_info).
//
// Values are plain text. Pages build links from them (mailto:,
// https://wa.me/, https://t.me/, http(s) links) and never render HTML, so
// validation keeps every value to a shape that maps to a safe link.
package contactinfo

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/config"
)

// Length caps, in characters.
const (
	MaxEmail  = 254
	MaxHandle = 100
	MaxURL    = 2048
	MaxLabel  = 60
	MaxNote   = 280
)

// Viewer is one viewer's contact details. Only the owner sees them.
type Viewer struct {
	Email    string `json:"email"`
	Discord  string `json:"discord"`
	WhatsApp string `json:"whatsapp"`
	Telegram string `json:"telegram"`
	Note     string `json:"note"`
}

// Problem is one invalid field, named by its JSON key.
type Problem struct {
	Field   string
	Message string
}

var (
	// emailAddress is the HTML living standard's valid e-mail address.
	emailAddress   = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_{|}~-]+@[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
	discordName    = regexp.MustCompile(`^[A-Za-z0-9_.]{2,32}(#[0-9]{4})?$`)
	discordHosts   = map[string]bool{"discord.gg": true, "discord.com": true, "discordapp.com": true, "www.discord.com": true, "www.discordapp.com": true}
	invitePath     = regexp.MustCompile(`^/(invite/)?[A-Za-z0-9-]{2,64}/?$`)
	phoneDigits    = regexp.MustCompile(`^\+?[0-9]{6,15}$`)
	waPath         = regexp.MustCompile(`^/[0-9]{6,15}/?$`)
	telegramName   = regexp.MustCompile(`^@[A-Za-z0-9_]{5,32}$`)
	telegramPath   = regexp.MustCompile(`^/(\+[A-Za-z0-9_-]{8,64}|joinchat/[A-Za-z0-9_-]{8,64}|[A-Za-z0-9_]{5,32})/?$`)
	phoneSeparator = strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "")
)

// Normalize trims every field.
func (v Viewer) Normalize() Viewer {
	return Viewer{
		Email:    strings.TrimSpace(v.Email),
		Discord:  strings.TrimSpace(v.Discord),
		WhatsApp: strings.TrimSpace(v.WhatsApp),
		Telegram: strings.TrimSpace(v.Telegram),
		Note:     strings.TrimSpace(v.Note),
	}
}

// Empty reports whether every field is blank.
func (v Viewer) Empty() bool { return v.Normalize() == Viewer{} }

// NormalizeOwner trims every field of the owner's contact.
func NormalizeOwner(c config.OwnerContact) config.OwnerContact {
	return config.OwnerContact{
		Email:      strings.TrimSpace(c.Email),
		Discord:    strings.TrimSpace(c.Discord),
		WhatsApp:   strings.TrimSpace(c.WhatsApp),
		Telegram:   strings.TrimSpace(c.Telegram),
		OtherURL:   strings.TrimSpace(c.OtherURL),
		OtherLabel: strings.TrimSpace(c.OtherLabel),
		Note:       strings.TrimSpace(c.Note),
	}
}

// Validate reports every invalid field of a viewer's contact.
func Validate(v Viewer) []Problem {
	v = v.Normalize()
	var out []Problem
	add := func(field, msg string) {
		if msg != "" {
			out = append(out, Problem{Field: field, Message: msg})
		}
	}
	add("email", checkEmail(v.Email))
	add("discord", checkDiscord(v.Discord))
	add("whatsapp", checkWhatsApp(v.WhatsApp))
	add("telegram", checkTelegram(v.Telegram))
	add("note", checkNote(v.Note))
	return out
}

// ValidateOwner reports every invalid field of the owner's contact.
func ValidateOwner(c config.OwnerContact) []Problem {
	c = NormalizeOwner(c)
	out := Validate(Viewer{Email: c.Email, Discord: c.Discord, WhatsApp: c.WhatsApp, Telegram: c.Telegram, Note: c.Note})
	if msg := checkURL(c.OtherURL); msg != "" {
		out = append(out, Problem{Field: "otherUrl", Message: msg})
	}
	switch {
	case utf8.RuneCountInString(c.OtherLabel) > MaxLabel:
		out = append(out, Problem{Field: "otherLabel", Message: "must be at most 60 characters"})
	case hasControl(c.OtherLabel, false):
		out = append(out, Problem{Field: "otherLabel", Message: "must be one line of text"})
	case c.OtherLabel != "" && c.OtherURL == "":
		out = append(out, Problem{Field: "otherUrl", Message: "is required with a label"})
	}
	return out
}

// PublicOwner is the owner's contact as viewers see it: trimmed, with any
// value that does not validate (a hand-edited config.json) left out.
func PublicOwner(c config.OwnerContact) config.OwnerContact {
	c = NormalizeOwner(c)
	bad := map[string]bool{}
	for _, p := range ValidateOwner(c) {
		bad[p.Field] = true
	}
	drop := func(field string, value *string) {
		if bad[field] {
			*value = ""
		}
	}
	drop("email", &c.Email)
	drop("discord", &c.Discord)
	drop("whatsapp", &c.WhatsApp)
	drop("telegram", &c.Telegram)
	drop("note", &c.Note)
	drop("otherLabel", &c.OtherLabel)
	if bad["otherUrl"] || c.OtherURL == "" {
		c.OtherURL, c.OtherLabel = "", ""
	}
	return c
}

func checkEmail(s string) string {
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > MaxEmail {
		return "must be at most 254 characters"
	}
	if !emailAddress.MatchString(s) {
		return "must be an email address like name@example.com"
	}
	return ""
}

func checkDiscord(s string) string {
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > MaxHandle {
		return "must be at most 100 characters"
	}
	if discordName.MatchString(s) {
		return ""
	}
	if u, ok := parseHTTP(s); ok && discordHosts[strings.ToLower(u.Host)] && invitePath.MatchString(u.Path) && u.RawQuery == "" && u.Fragment == "" {
		return ""
	}
	return "must be a Discord username or an invite link like https://discord.gg/abc"
}

func checkWhatsApp(s string) string {
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > MaxHandle {
		return "must be at most 100 characters"
	}
	if phoneDigits.MatchString(phoneSeparator.Replace(s)) {
		return ""
	}
	if u, ok := parseHTTP(s); ok && u.Scheme == "https" && strings.EqualFold(u.Host, "wa.me") && waPath.MatchString(u.Path) && u.Fragment == "" {
		return ""
	}
	return "must be a phone number like +15551234567 or a https://wa.me/ link"
}

func checkTelegram(s string) string {
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > MaxHandle {
		return "must be at most 100 characters"
	}
	if telegramName.MatchString(s) {
		return ""
	}
	if u, ok := parseHTTP(s); ok && u.Scheme == "https" && (strings.EqualFold(u.Host, "t.me") || strings.EqualFold(u.Host, "telegram.me")) && telegramPath.MatchString(u.Path) && u.RawQuery == "" && u.Fragment == "" {
		return ""
	}
	return "must be an @name or a https://t.me/ link"
}

func checkURL(s string) string {
	if s == "" {
		return ""
	}
	if len(s) > MaxURL {
		return "must be at most 2048 characters"
	}
	if _, ok := parseHTTP(s); !ok {
		return "must be an http(s) URL"
	}
	return ""
}

func checkNote(s string) string {
	if utf8.RuneCountInString(s) > MaxNote {
		return "must be at most 280 characters"
	}
	if hasControl(s, true) {
		return "must be plain text"
	}
	return ""
}

// parseHTTP accepts an absolute http(s) URL with a host and no user info.
func parseHTTP(s string) (*url.URL, bool) {
	if hasControl(s, false) || strings.ContainsAny(s, " \"<>\\`") {
		return nil, false
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return nil, false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		u.Scheme = strings.ToLower(u.Scheme)
		return u, true
	}
	return nil, false
}

func hasControl(s string, allowNewline bool) bool {
	for _, r := range s {
		if allowNewline && r == '\n' {
			continue
		}
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return true
		}
	}
	return false
}

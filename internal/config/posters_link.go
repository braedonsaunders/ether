package config

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// A PostersPlus link carries a whole poster style as its query, next to the
// title it was copied for and the keys of the services it asks. The names are
// from the project's public URL_REFERENCE.md.

const postersPlusLinkLimit = 8192

var postersPlusTitle = []string{
	"tmdb_id", "imdb_id", "stremio_id", "anilist_id", "kitsu_id", "mal_id", "type", "season", "episode", "shape",
	// Not a look: how the link was shared, and what makes an answer other than a poster.
	"share", "pp_ts", "debug", "nocache",
}

var postersPlusKey = regexp.MustCompile(`^[a-z0-9_]*(key|token|secret|password|auth)[a-z0-9_]*$`)

// WithPostersPlusLink takes the link in BaseURL apart: BaseURL keeps the server
// and the style as written, APIKey takes its access key and URLTemplate its other
// keys, because these two are stored sealed and never shown.
func (a PosterAccount) WithPostersPlusLink() PosterAccount {
	base, query, ok := strings.Cut(strings.TrimSpace(a.BaseURL), "?")
	if !ok {
		return a
	}
	var style, keys []string
	for part := range strings.SplitSeq(query, "&") {
		rawName, rawValue, _ := strings.Cut(part, "=")
		name, nameErr := url.QueryUnescape(rawName)
		value, valueErr := url.QueryUnescape(rawValue)
		name = strings.ToLower(strings.TrimSpace(name))
		switch {
		case postersPlusKey.MatchString(name):
			value = strings.TrimSpace(value)
			if valueErr != nil || value == "" || strings.ContainsAny(value, "{}") {
				continue
			}
			if name == "access_key" {
				a.APIKey = value
			} else {
				keys = append(keys, name+"="+url.QueryEscape(value))
			}
		case part == "" || nameErr == nil && slices.Contains(postersPlusTitle, name) || strings.ContainsAny(value, "{}"):
		default:
			style = append(style, part)
		}
	}
	a.BaseURL = base
	if len(style) > 0 {
		a.BaseURL += "?" + strings.Join(style, "&")
	}
	if len(keys) > 0 {
		a.URLTemplate = strings.Join(keys, "&")
	}
	return a
}

// PostersPlusShared reports that BaseURL is a share link. It names the public
// server, not the one of whoever pastes it, and is meant for its style only.
func (a PosterAccount) PostersPlusShared() bool {
	_, query, _ := strings.Cut(a.BaseURL, "?")
	return slices.Contains(strings.Split(strings.TrimSpace(query), "&"), "share=1")
}

// PostersPlusServer is where an account's keys go: its address without the style.
func (a PosterAccount) PostersPlusServer() string {
	base, _, _ := strings.Cut(a.BaseURL, "?")
	return strings.TrimSuffix(strings.TrimRight(base, "/"), "/poster")
}

// PostersPlusURL is the poster of one title in the account's style.
func (a PosterAccount) PostersPlusURL(title url.Values) string {
	_, style, _ := strings.Cut(a.BaseURL, "?")
	if a.APIKey != "" {
		title.Set("access_key", a.APIKey)
	}
	query := []string{title.Encode()}
	if style != "" {
		query = slices.Insert(query, 0, style)
	}
	// An account from before the links can still hold a template of another service.
	keys, _ := url.ParseQuery(a.URLTemplate)
	for name := range keys {
		if !postersPlusKey.MatchString(name) {
			delete(keys, name)
		}
	}
	if len(keys) > 0 {
		query = append(query, keys.Encode())
	}
	return a.PostersPlusServer() + "/poster?" + strings.Join(query, "&")
}

func (a PosterAccount) validPostersPlusLink() bool {
	u, err := url.Parse(a.BaseURL)
	if err != nil || !posterURL(u) || strings.ContainsAny(a.BaseURL, "{}") {
		return false
	}
	_, err = url.ParseQuery(u.RawQuery)
	return err == nil && a.WithPostersPlusLink() == a
}

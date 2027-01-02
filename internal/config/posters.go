package config

import (
	"cmp"
	"errors"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// Posters configures optional owner-supplied artwork. Templates are secrets:
// exported provider URLs can embed account configuration and credentials.
type PosterAccount struct {
	Enabled     bool   `json:"enabled"`
	BaseURL     string `json:"baseUrl"`
	APIKey      string `json:"apiKey"`
	URLTemplate string `json:"urlTemplate"`
	Profile     string `json:"profile"`
}
type PosterAccounts struct {
	PostersPlus   PosterAccount `json:"postersplus"`
	XRDB          PosterAccount `json:"xrdb"`
	BetterPosters PosterAccount `json:"betterposters"`
	RPDB          PosterAccount `json:"rpdb"`
	Custom        PosterAccount `json:"custom"`
}

func (p *PosterAccounts) Entries() map[string]*PosterAccount {
	return map[string]*PosterAccount{"postersplus": &p.PostersPlus, "xrdb": &p.XRDB, "betterposters": &p.BetterPosters, "rpdb": &p.RPDB, "custom": &p.Custom}
}

var posterSourceID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.:-]{0,199}$`)

type Posters struct {
	Order        []string       `json:"order,omitempty"`
	OwnerEnabled *bool          `json:"ownerEnabled,omitempty"`
	AssetFolder  string         `json:"assetFolder,omitempty"`
	Accounts     PosterAccounts `json:"accounts"`
	Version      int            `json:"version,omitempty"`
	Generation   uint64         `json:"generation,omitempty"`
	Enabled      bool           `json:"enabled"`
	Source       string         `json:"source"`
	BaseURL      string         `json:"baseUrl"`
	APIKey       string         `json:"apiKey"`
	URLTemplate  string         `json:"urlTemplate"`
	Profile      string         `json:"profile"`
}

// Normalize migrates the original single-provider settings without activating unused credentials.
func (p Posters) Normalize() Posters {
	if p.Version == 0 {
		if a := p.Accounts.Entries()[p.Source]; a != nil && p.Enabled {
			*a = PosterAccount{true, p.BaseURL, p.APIKey, p.URLTemplate, p.Profile}
		} else {
			p.Source = "tmdb"
		}
		p.Version = 1
		p.Enabled = false
		p.BaseURL, p.APIKey, p.URLTemplate, p.Profile = "", "", "", ""
	}
	return p
}

// EffectiveOrder keeps the owner first for legacy and default settings.
func (p Posters) EffectiveOrder() []string {
	if len(p.Order) > 0 {
		return p.Order
	}
	p = p.Normalize()
	if p.Source != "" && p.Source != "owner" && p.Source != "tmdb" {
		return []string{"owner", p.Source, "tmdb"}
	}
	return []string{"owner", "tmdb"}
}

func (p Posters) Selected() Posters {
	p = p.Normalize()
	a := p.Accounts.Entries()[p.Source]
	if a == nil || !a.Enabled {
		return Posters{Generation: p.Generation}
	}
	if p.Source == "postersplus" {
		*a = a.WithPostersPlusLink()
	}
	return Posters{Generation: p.Generation, Enabled: true, Source: p.Source, BaseURL: a.BaseURL, APIKey: a.APIKey, URLTemplate: a.URLTemplate, Profile: a.Profile}
}
func PostersEqual(a, b Posters) bool {
	if !slices.Equal(a.Order, b.Order) {
		return false
	}
	a.Order, b.Order = nil, nil
	return reflect.DeepEqual(a, b)
}

// PosterFieldError is what is wrong with one field, named by its path below posters.
type PosterFieldError struct{ Field, Message string }

func (e *PosterFieldError) Error() string { return e.Message }

// The console has these texts in every language (translateConfigMessage).
const (
	posterAddressMissing = "is required for this service"
	posterAddressWrong   = "Enter a web address that starts with http:// or https://."
)

// posterAddress names the plain fault of an address in field: none, or not a web address.
func posterAddress(field, address string) error {
	if address == "" {
		return &PosterFieldError{field, posterAddressMissing}
	}
	if u, err := url.Parse(address); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return &PosterFieldError{field, posterAddressWrong}
	}
	return nil
}

// posterTokens are the placeholders of a poster template. One with a question mark
// may stay empty. {id} is the title's IMDb id, or tmdb: and its TMDB id. {shape} is
// always a poster.
var posterTokens = regexp.MustCompile(`\{(imdb_id|tmdb_id|id|type|shape|api_key)\??\}`)

var posterUnknown = regexp.MustCompile(`\{[^{}]{1,40}\}`)

// FillPosterTemplate puts a title's values into a template. A parameter whose
// optional value is empty is left out. False means that the title lacks a value the
// template needs. Path and query are filled one by one, so a value adds no field.
func FillPosterTemplate(template string, values map[string]string) (string, bool) {
	ok, some := true, false
	fill := func(text string, escape func(string) string) (filled string, dropped bool) {
		filled = posterTokens.ReplaceAllStringFunc(text, func(token string) string {
			name := strings.TrimSuffix(strings.Trim(token, "{}"), "?")
			value, id := values[name], name == "id" || strings.HasSuffix(name, "_id")
			some = some || id && value != ""
			if value == "" && name != "api_key" {
				ok = ok && strings.HasSuffix(token, "?}")
				dropped = true
			}
			return escape(value)
		})
		return filled, dropped
	}
	// A question mark in a path's placeholder does not begin the query.
	cut := strings.Index(posterTokens.ReplaceAllStringFunc(template, func(token string) string { return strings.Repeat("-", len(token)) }), "?")
	address, query := template, ""
	if cut >= 0 {
		address, query = template[:cut], template[cut+1:]
	}
	address, _ = fill(address, url.PathEscape)
	var kept []string
	for part := range strings.SplitSeq(query, "&") {
		if part, dropped := fill(part, url.QueryEscape); part != "" && !dropped {
			kept = append(kept, part)
		}
	}
	if len(kept) > 0 {
		address += "?" + strings.Join(kept, "&")
	}
	return address, ok && some
}

func (p Posters) Validate() error {
	seen := make(map[string]bool, len(p.Order))
	for _, id := range p.Order {
		if !posterSourceID.MatchString(id) || seen[id] {
			return errors.New("choose distinct poster sources")
		}
		seen[id] = true
	}

	if p.AssetFolder != "" {
		if !filepath.IsAbs(p.AssetFolder) {
			return errors.New("choose an absolute folder")
		}
		resolved, err := filepath.EvalSymlinks(p.AssetFolder)
		if err != nil {
			return err
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return err
		}
		if !info.IsDir() || resolved != filepath.Clean(p.AssetFolder) {
			return errors.New("choose a folder without symbolic links")
		}
	}
	if p.Version > 0 {
		accounts := p.Accounts.Entries()
		for _, source := range slices.Sorted(maps.Keys(accounts)) {
			a := accounts[source]
			if source == "postersplus" {
				*a = a.WithPostersPlusLink()
			}
			if err := (Posters{Enabled: a.Enabled, Source: source, BaseURL: a.BaseURL, APIKey: a.APIKey, URLTemplate: a.URLTemplate, Profile: a.Profile}).Validate(); err != nil {
				if field := (*PosterFieldError)(nil); errors.As(err, &field) {
					return &PosterFieldError{"accounts." + source + "." + field.Field, field.Message}
				}
				return err
			}
		}
		if p.Source != "" && p.Source != "tmdb" && p.Source != "owner" {
			a := p.Accounts.Entries()[p.Source]
			if a == nil || !a.Enabled {
				return errors.New("choose a configured poster source")
			}
		}
		return nil
	}
	addressLimit := 2048
	if p.Source == "postersplus" {
		addressLimit = postersPlusLinkLimit
	}
	if len(p.URLTemplate) > 8192 || len(p.APIKey) > 2048 || len(p.BaseURL) > addressLimit || len(p.Profile) > 256 {
		return errors.New("poster settings exceed length limit")
	}
	if !p.Enabled {
		return nil
	}
	switch p.Source {
	case "rpdb":
		if p.APIKey == "" {
			return &PosterFieldError{"apiKey", "An API key is required."}
		}
	case "postersplus":
		if err := posterAddress("baseUrl", p.BaseURL); err != nil {
			return err
		}
		if !(PosterAccount{BaseURL: p.BaseURL, APIKey: p.APIKey, URLTemplate: p.URLTemplate}).validPostersPlusLink() {
			return &PosterFieldError{"baseUrl", "PostersPlus needs the HTTP(S) address of its server or a settings link, without a user name"}
		}
	case "xrdb":
		if err := posterAddress("baseUrl", p.BaseURL); err != nil {
			return err
		}
		u, e := url.Parse(p.BaseURL)
		if e != nil || !posterURL(u) || u.RawQuery != "" || strings.ContainsAny(p.BaseURL, "{}") {
			return &PosterFieldError{"baseUrl", "poster provider requires an HTTP(S) base URL without credentials or query"}
		}
	case "betterposters", "custom":
		template := p.URLTemplate
		if template == "" && p.Source == "betterposters" {
			return nil
		}
		if err := posterAddress("urlTemplate", template); err != nil {
			return err
		}
		u, e := url.Parse(posterTokens.ReplaceAllString(template, "{$1}"))
		if e != nil || !posterURL(u) || strings.ContainsAny(u.Host, "{}") {
			return &PosterFieldError{"urlTemplate", "poster template requires a fixed HTTP(S) host without user information"}
		}
		if p.Source == "betterposters" && (u.Scheme != "https" || u.Host != "btttr.cc") {
			return &PosterFieldError{"urlTemplate", "BetterPosters links start with https://btttr.cc."}
		}
		used := map[string]bool{}
		for _, token := range posterTokens.FindAllStringSubmatch(template, -1) {
			used[token[1]] = true
		}
		if !used["imdb_id"] && !used["id"] && !used["tmdb_id"] || used["tmdb_id"] && !used["type"] {
			return &PosterFieldError{"urlTemplate", "The link needs {imdb_id}, or {tmdb_id} and {type}, so each title gets its own poster."}
		}
		if rest := posterTokens.ReplaceAllString(template, ""); strings.ContainsAny(rest, "{}") {
			unknown := cmp.Or(posterUnknown.FindString(rest), "{")
			return &PosterFieldError{"urlTemplate", "Ether can't fill in " + unknown + "."}
		}
	default:
		return errors.New("choose a supported poster source")
	}
	return nil
}
func posterURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

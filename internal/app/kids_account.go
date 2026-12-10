package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/safety"
)

// A kids account is not a stored flag. A viewer is a kids account while
// four settings all hold: a rating limit no higher than PG-13 and TV-14
// (safety.KidsRatingOK), no access to a library for adults, "kids" among
// the allowed tags, and access to the shared Kids libraries. When the
// owner changes any one by hand, the viewer is a normal account again and
// every setting stays as the owner left it. Time limits are separate: they
// work for any viewer, and the owner tunes them freely without losing the
// kids status. The switch only fills in an age group's defaults
// (safety.ApplyKidsDefaults) where the owner set nothing.

const (
	kidsTag = "kids"

	kidsLibraryMarker = "safety:kids-library:"  // + movie|show
	adultLibraryMark  = "safety:adult-library:" // + library id: yes|no
)

// Viewer kids states: a kids account, or a normal account.
const (
	kidsStateKids = "kids"
	kidsStateOff  = "off"
)

var kidsLibrariesMu sync.Mutex

type kidsLibraryRef struct {
	ID        core.LibraryID `json:"id"`
	Name      string         `json:"name"`
	MediaType core.MediaType `json:"mediaType"`
}

// adultLibrary is a library treated as one for adults, and why.
type adultLibrary struct {
	ID     core.LibraryID `json:"id"`
	Name   string         `json:"name"`
	Adult  bool           `json:"adult"`
	Reason string         `json:"reason"` // owner|plugin|name|rules|"" (not adult)
	// Detected is what detection alone says; Adult differs when the owner
	// marked the library by hand.
	Detected bool `json:"detected"`
	Marked   bool `json:"marked"`
}

type kidsChecks struct {
	Rating  bool `json:"rating"`
	NoAdult bool `json:"noAdult"`
	Tag     bool `json:"tag"`
	Library bool `json:"library"`
}

type kidsStatus struct {
	State          string           `json:"state"`
	Checks         kidsChecks       `json:"checks"`
	KidsLibraries  []kidsLibraryRef `json:"kidsLibraries"`
	AdultLibraries []adultLibrary   `json:"adultLibraries"`
	// AdultAccess lists the adult libraries this viewer can open.
	AdultAccess []core.LibraryID `json:"adultAccess"`
	// Age is the age group the switch fills defaults from: the one it last
	// used, else the default.
	Age string `json:"age"`
}

// adultWordIn reports whether text names adult content as a word: "adult"
// (not "young adult"), "xxx", "nsfw", "18+", "erotic", or a word holding
// "porn" or "hentai".
func adultWordIn(text string) bool {
	tokens := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+'
	})
	for i, tok := range tokens {
		switch tok {
		case "adult", "adults":
			if i > 0 && tokens[i-1] == "young" {
				continue
			}
			return true
		case "xxx", "nsfw", "18+", "erotic", "erotica":
			return true
		}
		if strings.Contains(tok, "porn") || strings.Contains(tok, "hentai") {
			return true
		}
	}
	return false
}

func ruleValues(raw json.RawMessage) []string {
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	return nil
}

// adultRules reports whether a library's show rules pick adult titles: only
// NC-17-level ratings, or adult keywords, genres or tags.
func adultRules(rules []core.LibraryExclusion) bool {
	strong := contentrating.StrongAdultKeywords()
	for _, group := range rules {
		if group.Action != "show" {
			continue
		}
		for _, r := range group.Rules {
			if r.Op != "in" && r.Op != "is" {
				continue
			}
			values := ruleValues(r.Value)
			if len(values) == 0 {
				continue
			}
			switch r.Field {
			case "contentRating":
				all := true
				for _, v := range values {
					if contentrating.LevelOf(v) != contentrating.Adult {
						all = false
					}
				}
				if all {
					return true
				}
			case "keyword", "genre", core.RuleFieldTag:
				for _, v := range values {
					if adultWordIn(v) || slices.Contains(strong, strings.ToLower(strings.TrimSpace(v))) {
						return true
					}
				}
			}
		}
	}
	return false
}

// detectAdult is why a library looks like one for adults, or "".
func detectAdult(lib core.Library) string {
	switch {
	case lib.Source == core.LibraryPlugin && (adultWordIn(lib.PluginID) || adultWordIn(lib.KindKey)):
		return "plugin"
	case adultWordIn(lib.Name) || adultWordIn(lib.Key):
		return "name"
	case adultRules(lib.Rules):
		return "rules"
	}
	return ""
}

// adultLibraries lists every library with whether kids lose access to it.
// The owner's mark wins; otherwise the plugin, the name and the rules decide.
func (a *App) adultLibraries(ctx context.Context) ([]adultLibrary, error) {
	libs, err := a.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]adultLibrary, 0, len(libs))
	for _, lib := range libs {
		reason := detectAdult(lib)
		row := adultLibrary{ID: lib.ID, Name: lib.Name, Reason: reason, Adult: reason != "", Detected: reason != ""}
		if mark, ok, err := a.libraries.State(ctx, adultLibraryMark+strconv.FormatInt(int64(lib.ID), 10)); err == nil && ok {
			row.Marked = true
			row.Adult = mark == "yes"
			row.Reason = ""
			if row.Adult {
				row.Reason = "owner"
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// markAdultLibrary records the owner's choice for one library; nil returns
// it to detection.
func (a *App) markAdultLibrary(ctx context.Context, id core.LibraryID, adult *bool) error {
	if _, err := a.libraries.Get(ctx, id); err != nil {
		return err
	}
	value := ""
	if adult != nil {
		value = "no"
		if *adult {
			value = "yes"
		}
	}
	return a.libraries.SetState(ctx, adultLibraryMark+strconv.FormatInt(int64(id), 10), value)
}

func kidsLibraryRules(mediaType core.MediaType) []core.LibraryExclusion {
	return []core.LibraryExclusion{{
		Name: "Kids", Action: "show", MediaType: string(mediaType), Match: "all",
		Rules: []core.CollectionRule{{Field: core.RuleFieldTag, Op: "in", Value: json.RawMessage(`["kids"]`)}},
	}}
}

// isKidsLibrary reports whether an owner library already shows exactly the
// titles tagged kids, so the switch adopts it instead of adding another.
func isKidsLibrary(lib core.Library, mediaType core.MediaType) bool {
	if lib.Source != core.LibraryCatalog || lib.MediaType != mediaType || lib.VisibilityDefault != "hide" || len(lib.Rules) != 1 || lib.CollectionID != 0 {
		return false
	}
	g := lib.Rules[0]
	if g.Action != "show" || len(g.Rules) != 1 || g.Rules[0].Field != core.RuleFieldTag || (g.Rules[0].Op != "in" && g.Rules[0].Op != "is") {
		return false
	}
	values := ruleValues(g.Rules[0].Value)
	return len(values) == 1 && strings.EqualFold(strings.TrimSpace(values[0]), kidsTag)
}

// kidsLibraries finds the shared Kids Movies and Kids TV libraries: by the
// marker recorded when they were made (so a rename keeps them), else an
// owner library that shows exactly the kids tag. With create it makes the
// missing ones, once, published to every app.
func (a *App) kidsLibraries(ctx context.Context, create bool) ([]kidsLibraryRef, error) {
	kidsLibrariesMu.Lock()
	defer kidsLibrariesMu.Unlock()
	var out []kidsLibraryRef
	created := false
	for _, kind := range []struct {
		mediaType core.MediaType
		name      string
	}{{core.TypeMovie, "Kids Movies"}, {core.TypeShow, "Kids TV"}} {
		marker := kidsLibraryMarker + string(kind.mediaType)
		var found *core.Library
		if raw, ok, err := a.libraries.State(ctx, marker); err != nil {
			return nil, err
		} else if ok {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
				if lib, err := a.libraries.Get(ctx, core.LibraryID(id)); err == nil {
					found = &lib
				}
			}
		}
		if found == nil {
			libs, err := a.libraries.List(ctx)
			if err != nil {
				return nil, err
			}
			for i := range libs {
				if isKidsLibrary(libs[i], kind.mediaType) {
					found = &libs[i]
					break
				}
			}
			if found == nil && create {
				lib, err := a.libraries.Create(ctx, kind.name, kind.mediaType, kidsLibraryRules(kind.mediaType), "hide",
					libraries.DefaultPresentations(kind.mediaType), libraries.WithMetadataSource(string(a.defaultMetadataSource(kind.mediaType))))
				if err != nil {
					return nil, fmt.Errorf("create %s: %w", kind.name, err)
				}
				found = &lib
				created = true
			}
			if found != nil {
				if err := a.libraries.SetState(ctx, marker, strconv.FormatInt(int64(found.ID), 10)); err != nil {
					return nil, err
				}
			}
		}
		if found != nil {
			out = append(out, kidsLibraryRef{ID: found.ID, Name: found.Name, MediaType: kind.mediaType})
		}
	}
	if created {
		a.publishLibrarySections()
	}
	return out, nil
}

// effectiveLibraries is what u can open: the explicit list, or every
// library when the list is empty.
func effectiveLibraries(u *core.User, all []adultLibrary) []core.LibraryID {
	if len(u.AllowedLibraries) > 0 {
		return u.AllowedLibraries
	}
	ids := make([]core.LibraryID, 0, len(all))
	for _, lib := range all {
		ids = append(ids, lib.ID)
	}
	return ids
}

// evaluateKids derives u's kids state from its settings.
func evaluateKids(u *core.User, p safety.Policy, adult []adultLibrary, kids []kidsLibraryRef) kidsStatus {
	out := kidsStatus{State: kidsStateOff, KidsLibraries: kids, AdultLibraries: adult, AdultAccess: []core.LibraryID{}, Age: safety.NormalizeKidsAge(p.KidsAge)}
	if out.KidsLibraries == nil {
		out.KidsLibraries = []kidsLibraryRef{}
	}
	if out.AdultLibraries == nil {
		out.AdultLibraries = []adultLibrary{}
	}
	if u == nil || u.IsOwner {
		return out
	}
	access := effectiveLibraries(u, adult)
	out.Checks.Rating = safety.KidsRatingOK(u.MaxContentRating)
	out.Checks.Tag = slices.ContainsFunc(p.AllowedTags, func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), kidsTag) })
	for _, lib := range adult {
		if lib.Adult && slices.Contains(access, lib.ID) {
			out.AdultAccess = append(out.AdultAccess, lib.ID)
		}
	}
	out.Checks.NoAdult = len(out.AdultAccess) == 0
	out.Checks.Library = len(kids) == 2
	for _, lib := range kids {
		if !slices.Contains(access, lib.ID) {
			out.Checks.Library = false
		}
	}
	if c := out.Checks; c.Rating && c.NoAdult && c.Tag && c.Library {
		out.State = kidsStateKids
	}
	return out
}

func (a *App) kidsStatusOf(ctx context.Context, viewerID int64) (*core.User, safety.Policy, kidsStatus, error) {
	u, err := a.users.User(ctx, viewerID)
	if err != nil || u == nil {
		return nil, safety.Policy{}, kidsStatus{}, core.ErrNotFound
	}
	adult, err := a.adultLibraries(ctx)
	if err != nil {
		return nil, safety.Policy{}, kidsStatus{}, err
	}
	kids, err := a.kidsLibraries(ctx, false)
	if err != nil {
		return nil, safety.Policy{}, kidsStatus{}, err
	}
	p := a.safety.Get(viewerID)
	return u, p, evaluateKids(u, p, adult, kids), nil
}

// errKidsOwner refuses the switch on the owner, who has no limits.
var errKidsOwner = errors.New("the owner cannot be a kids account")

// applyKids turns the kids account on for an age group, in one action on
// the server: the age group's rating limit (see safety.KidsRating), no
// adult libraries (only removed when the viewer has them), the kids tag,
// the Kids libraries, and the age group's time limits, bedtime, warnings
// and paused stop where the owner set nothing. Called again with another
// age group, it moves values still at the old group's defaults to the new
// one's. It returns what changed.
func (a *App) applyKids(ctx context.Context, viewerID int64, age string) ([]string, error) {
	u, err := a.users.User(ctx, viewerID)
	if err != nil || u == nil {
		return nil, core.ErrNotFound
	}
	if u.IsOwner {
		return nil, errKidsOwner
	}
	kids, err := a.kidsLibraries(ctx, true)
	if err != nil {
		return nil, err
	}
	adult, err := a.adultLibraries(ctx)
	if err != nil {
		return nil, err
	}
	p := a.safety.Get(viewerID)
	if strings.TrimSpace(age) == "" {
		age = p.KidsAge
	}
	age = safety.NormalizeKidsAge(age)
	var changes []string
	next := *u
	if rating := safety.KidsRating(u.MaxContentRating, p.KidsAge, age); rating != u.MaxContentRating {
		next.MaxContentRating = rating
		changes = append(changes, "rating")
	}
	isAdult := func(id core.LibraryID) bool {
		return slices.ContainsFunc(adult, func(l adultLibrary) bool { return l.ID == id && l.Adult })
	}
	// The list is always explicit afterwards: "every library" would open a
	// library for adults added later, such as a newly installed plugin.
	access := effectiveLibraries(u, adult)
	list := slices.DeleteFunc(slices.Clone(access), isAdult)
	if len(list) != len(access) {
		changes = append(changes, "adult")
	}
	for _, lib := range kids {
		if !slices.Contains(list, lib.ID) {
			list = append(list, lib.ID)
			if !slices.Contains(changes, "library") {
				changes = append(changes, "library")
			}
		}
	}
	slices.Sort(list)
	if len(list) > 0 {
		next.AllowedLibraries = list
	}
	if !slices.ContainsFunc(p.AllowedTags, func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), kidsTag) }) {
		p.AllowedTags = append(p.AllowedTags, kidsTag)
		changes = append(changes, "tag")
	}
	changes = append(changes, safety.ApplyKidsDefaults(&p, p.KidsAge, age)...)
	if next.MaxContentRating != u.MaxContentRating || !slices.Equal(next.AllowedLibraries, u.AllowedLibraries) {
		if err := a.users.UpdateUser(ctx, next); err != nil {
			return nil, err
		}
	}
	if err := a.safety.Put(ctx, viewerID, p); err != nil {
		return nil, err
	}
	return changes, nil
}

// prefillKidsTimezone gives a viewer with no time zone the owner's zone
// (from the console) when it differs from the server's own right now. A
// viewer's existing zone, an unknown zone or one matching the server's
// offset changes nothing.
func (a *App) prefillKidsTimezone(ctx context.Context, viewerID int64, zone string, now time.Time) (bool, error) {
	zone = strings.TrimSpace(zone)
	if zone == "" {
		return false, nil
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return false, nil
	}
	p := a.safety.Get(viewerID)
	if p.Timezone != "" || p.Bedtime != nil && p.Bedtime.Timezone != "" {
		return false, nil
	}
	_, theirs := now.In(loc).Zone()
	_, ours := now.In(time.Local).Zone()
	if theirs == ours {
		return false, nil
	}
	p.Timezone = zone
	if p.Bedtime != nil {
		p.Bedtime.Timezone = zone
	}
	if err := a.safety.Put(ctx, viewerID, p); err != nil {
		return false, err
	}
	return true, nil
}

// friSatWeekendZones are the time zones of countries whose weekend is
// Friday and Saturday today. The United Arab Emirates (Asia/Dubai) moved to
// Saturday and Sunday in 2022, so it is not here. Asia/Tel_Aviv is an old
// name of Asia/Jerusalem that some systems still report.
var friSatWeekendZones = map[string]bool{
	"Africa/Algiers":  true, // Algeria
	"Africa/Cairo":    true, // Egypt
	"Africa/Khartoum": true, // Sudan
	"Africa/Tripoli":  true, // Libya
	"Asia/Aden":       true, // Yemen
	"Asia/Amman":      true, // Jordan
	"Asia/Baghdad":    true, // Iraq
	"Asia/Bahrain":    true, // Bahrain
	"Asia/Damascus":   true, // Syria
	"Asia/Dhaka":      true, // Bangladesh
	"Asia/Jerusalem":  true, // Israel
	"Asia/Kuwait":     true, // Kuwait
	"Asia/Muscat":     true, // Oman
	"Asia/Qatar":      true, // Qatar
	"Asia/Riyadh":     true, // Saudi Arabia
	"Asia/Tel_Aviv":   true, // Israel (old name)
	"Indian/Maldives": true, // Maldives
}

// weekendForZone is the weekend usual in zone's country: Friday and
// Saturday for friSatWeekendZones, else Saturday and Sunday.
func weekendForZone(zone string) string {
	if friSatWeekendZones[strings.TrimSpace(zone)] {
		return core.WeekendFriSat
	}
	return core.WeekendSatSun
}

// kidsWeekendZone is the zone the weekend prefill reads: the viewer's own
// time zone, else the console's (the owner's browser).
func kidsWeekendZone(p safety.Policy, console string) string {
	if p.Bedtime != nil && p.Bedtime.Timezone != "" {
		return p.Bedtime.Timezone
	}
	if p.Timezone != "" {
		return p.Timezone
	}
	return strings.TrimSpace(console)
}

// prefillKidsWeekend gives a viewer with no weekend choice the weekend of
// its time zone's country (see kidsWeekendZone and weekendForZone). A
// choice already made stays.
func (a *App) prefillKidsWeekend(ctx context.Context, viewerID int64, console string) (bool, error) {
	p := a.safety.Get(viewerID)
	if p.Weekend != "" {
		return false, nil
	}
	p.Weekend = weekendForZone(kidsWeekendZone(p, console))
	if err := a.safety.Put(ctx, viewerID, p); err != nil {
		return false, err
	}
	return true, nil
}

// undoKids makes the viewer a normal account. Without undo it removes only
// the kids tag (the "kids only" title filter) and keeps the rating limit,
// libraries and time limits as they are. With undo it also takes back what
// the switch adds: the Kids libraries, and the rating limit, time limits,
// bedtime, warnings and paused stop still at the age group's defaults. It
// never gives back an adult library: the owner opens one by hand if they
// mean to. console is the console's time zone: the weekend choice goes
// with undo only while it is still the one the switch filled in from the
// time zone.
func (a *App) undoKids(ctx context.Context, viewerID int64, undo bool, console string) ([]string, error) {
	u, err := a.users.User(ctx, viewerID)
	if err != nil || u == nil {
		return nil, core.ErrNotFound
	}
	if u.IsOwner {
		return nil, errKidsOwner
	}
	kids, err := a.kidsLibraries(ctx, false)
	if err != nil {
		return nil, err
	}
	adult, err := a.adultLibraries(ctx)
	if err != nil {
		return nil, err
	}
	p := a.safety.Get(viewerID)
	var changes []string
	next := *u
	if undo && strings.TrimSpace(u.MaxContentRating) != "" && contentrating.LevelOf(u.MaxContentRating) == contentrating.LevelOf(safety.KidsDefaultsFor(p.KidsAge).Rating) {
		next.MaxContentRating = ""
		changes = append(changes, "rating")
	}
	if undo && len(u.AllowedLibraries) > 0 {
		isKids := func(id core.LibraryID) bool {
			return slices.ContainsFunc(kids, func(l kidsLibraryRef) bool { return l.ID == id })
		}
		list := slices.DeleteFunc(slices.Clone(u.AllowedLibraries), isKids)
		if len(list) == 0 {
			// An empty list opens every library, adult ones included:
			// keep every other library that is not for adults instead.
			for _, lib := range adult {
				if !lib.Adult && !isKids(lib.ID) {
					list = append(list, lib.ID)
				}
			}
		}
		if len(list) > 0 && !slices.Equal(list, u.AllowedLibraries) {
			next.AllowedLibraries = list
			changes = append(changes, "library")
		}
	}
	tags := slices.DeleteFunc(slices.Clone(p.AllowedTags), func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), kidsTag) })
	if len(tags) != len(p.AllowedTags) {
		p.AllowedTags = tags
		changes = append(changes, "tag")
	}
	if undo {
		changes = append(changes, safety.ClearKidsDefaults(&p, p.KidsAge)...)
		if p.Weekend != "" && p.Weekend == weekendForZone(kidsWeekendZone(p, console)) {
			p.Weekend = ""
			changes = append(changes, "weekend")
		}
	}
	if next.MaxContentRating != u.MaxContentRating || !slices.Equal(next.AllowedLibraries, u.AllowedLibraries) {
		if err := a.users.UpdateUser(ctx, next); err != nil {
			return nil, err
		}
	}
	if err := a.safety.Put(ctx, viewerID, p); err != nil {
		return nil, err
	}
	return changes, nil
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/selfservice"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// "My settings" on /ether/me (admin.SelfService): a viewer changes some of
// their own settings, and the owner locks any of them per viewer from the
// viewer's console page. Values are written to their usual stores (safety
// policy, track preferences, Live TV policy, the user record); package
// selfservice keeps the locks, hidden libraries and Home rows, the library
// order, the adult libraries the owner turned on and the viewer's own
// catalogue hide rules.
//
// Lock default: unlocked, except a setting the owner already restricted for
// the viewer (a rating limit, a bedtime or allowed hours, blocked genres or
// keywords, Live TV off), which starts locked. The first save stores every
// lock, so an upgrade never lets a viewer remove a limit the owner set, and
// a limit the viewer sets for themselves later does not lock them out.
// Later, when the owner sets or changes one of those limits in the console,
// that setting locks again (selfServicePortal.OwnerRestricted); the owner
// can unlock it on purpose.
//
// What a viewer can never do here: change which libraries they may open,
// replace or skip the owner's catalogue rules (their own rules only hide
// more), or touch bitrate, height caps and subtitle styles or burn-in, which
// can force conversions on the server. A height cap the owner set keeps
// preferred quality locked.

// selfServiceRuntime is the App's My settings state.
type selfServiceRuntime struct {
	once  sync.Once
	docs  *selfservice.Store
	adult adultLibraryCache
	seed  sync.Once
}

// adultLibraryCache remembers which libraries come from an adult plugin.
type adultLibraryCache struct {
	mu  sync.Mutex
	at  time.Time
	ids map[core.LibraryID]bool
}

// adultLibraryTTL bounds how long a plugin's adult flag can go unseen.
const adultLibraryTTL = time.Minute

func (a *App) selfServiceStore() *selfservice.Store {
	a.selfService.once.Do(func() { a.selfService.docs = selfservice.New(a.db) })
	return a.selfService.docs
}

// adultLibraries are the libraries of plugins whose manifest is adult. They
// are hidden from every viewer the owner has not turned them on for.
func (a *App) adultLibraries(ctx context.Context) map[core.LibraryID]bool {
	c := &a.selfService.adult
	c.mu.Lock()
	ids, at := c.ids, c.at
	c.mu.Unlock()
	if ids != nil && time.Since(at) < adultLibraryTTL {
		return ids
	}
	next := map[core.LibraryID]bool{}
	if a.libraries != nil && a.pluginsRT != nil && a.pluginsRT.mgr != nil {
		libs, err := a.libraries.List(ctx)
		if err != nil {
			return ids
		}
		records, err := a.pluginsRT.mgr.MarketplaceRecords(ctx)
		if err != nil {
			return ids
		}
		for _, lib := range libs {
			if lib.PluginID == "" {
				continue
			}
			if rec, ok := records[lib.PluginID]; ok && rec.Manifest.MarketplaceAdult() {
				next[lib.ID] = true
			}
		}
	}
	c.mu.Lock()
	c.ids, c.at = next, time.Now()
	c.mu.Unlock()
	if len(next) > 0 {
		a.selfService.seed.Do(func() {
			libs := make([]int64, 0, len(next))
			for id := range next {
				libs = append(libs, int64(id))
			}
			go func() {
				if err := a.selfServiceStore().SeedAdultLibraries(context.WithoutCancel(ctx), libs, a.adultLibraryWatchers); err != nil {
					a.log.Warn("keeping adult libraries for current viewers failed", "error", err)
				}
			}()
		})
	}
	return next
}

// adultLibraryWatchers lists the viewers who played an item of a plugin
// library.
func (a *App) adultLibraryWatchers(ctx context.Context, library int64) ([]int64, error) {
	if a.state == nil {
		return nil, nil
	}
	return a.state.PluginLibraryWatchers(ctx, core.LibraryID(library))
}

// selfServiceLibraryLayout is experience.ServiceDeps.ViewerLibraryLayout:
// it drops the libraries the viewer hid and adult libraries the owner has
// not turned on for them, and applies their own order.
func (a *App) selfServiceLibraryLayout(ctx context.Context, v *core.User, views []frontend.View) []frontend.View {
	if v == nil || v.IsOwner || len(views) == 0 {
		return views
	}
	doc := a.selfServiceStore().Cached(ctx, v.ID)
	adult := a.adultLibraries(ctx)
	if len(doc.HiddenLibraries) == 0 && len(doc.LibraryOrder) == 0 && len(adult) == 0 {
		return views
	}
	return selfservice.Arrange(views, func(view frontend.View) int64 { return int64(view.LibraryID) }, func(view frontend.View) bool {
		return view.LibraryID > 0 && doc.HiddenLibrary(int64(view.LibraryID), adult[view.LibraryID])
	}, doc.LibraryOrder)
}

// selfServiceHiddenTitles is experience.RowServiceDeps.ViewerHiddenTitles:
// the keys of titles from a library the viewer hid, or from an adult
// library not turned on for them. Plugin titles carry their library.
// Catalogue movies belong to Movies and shows, seasons and episodes to
// Shows; another hidden catalogue library (an "Anime" library) hides the
// titles its scope holds, checked in one query per library through members.
func (a *App) selfServiceHiddenTitles(ctx context.Context, v *core.User, titles []core.Title, members func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, bool, error)) map[core.RatingKey]bool {
	if v == nil || v.IsOwner || len(titles) == 0 {
		return nil
	}
	doc := a.selfServiceStore().Cached(ctx, v.ID)
	adult := a.adultLibraries(ctx)
	hiddenLib := map[core.LibraryID]bool{}
	for _, id := range doc.HiddenLibraries {
		hiddenLib[core.LibraryID(id)] = true
	}
	for id := range adult {
		if doc.HiddenLibrary(int64(id), true) {
			hiddenLib[id] = true
		}
	}
	if len(hiddenLib) == 0 {
		return nil
	}
	out := map[core.RatingKey]bool{}
	var catalogue []core.Title
	for _, t := range titles {
		switch {
		case t.LibraryID > 0:
			if hiddenLib[t.LibraryID] {
				out[t.Key] = true
			}
		case t.Type == core.TypeMovie:
			if hiddenLib[core.LibraryMovies] {
				out[t.Key] = true
			} else {
				catalogue = append(catalogue, t)
			}
		default:
			if hiddenLib[core.LibraryShows] {
				out[t.Key] = true
			} else {
				catalogue = append(catalogue, t)
			}
		}
	}
	if members == nil || len(catalogue) == 0 {
		return out
	}
	// A season or episode belongs to its show's library.
	scopeKey := func(t core.Title) core.RatingKey {
		if t.Type != core.TypeMovie && t.Type != core.TypeShow && t.ShowKey != 0 {
			return t.ShowKey
		}
		return t.Key
	}
	keys := make([]core.RatingKey, 0, len(catalogue))
	for _, t := range catalogue {
		keys = append(keys, scopeKey(t))
	}
	for lib := range hiddenLib {
		if lib == core.LibraryMovies || lib == core.LibraryShows || adult[lib] {
			continue
		}
		in, scoped, err := members(ctx, lib, keys)
		if err != nil || !scoped {
			continue
		}
		for _, t := range catalogue {
			if in[scopeKey(t)] {
				out[t.Key] = true
			}
		}
	}
	return out
}

// selfServiceLibraryLayoutActive reports whether selfServiceLibraryLayout
// changes anything for the viewer.
func (a *App) selfServiceLibraryLayoutActive(ctx context.Context, v *core.User) bool {
	if v == nil || v.IsOwner {
		return false
	}
	doc := a.selfServiceStore().Cached(ctx, v.ID)
	return len(doc.HiddenLibraries) > 0 || len(doc.LibraryOrder) > 0 || len(a.adultLibraries(ctx)) > 0
}

// selfServiceRowHidden is experience.RowServiceDeps.ViewerRowHidden.
func (a *App) selfServiceRowHidden(ctx context.Context, v *core.User, kind string) bool {
	return v != nil && !v.IsOwner && a.selfServiceStore().Cached(ctx, v.ID).RowHidden(kind)
}

// selfServiceRowsShown is experience.RowServiceDeps.ViewerRowsShown.
func (a *App) selfServiceRowsShown(_ context.Context, v *core.User, kinds []string) {
	if v != nil && !v.IsOwner {
		a.selfServiceStore().NoteHomeRows(v.ID, kinds)
	}
}

// applyViewerPreferredQuality turns the viewer's own preferred quality into
// a soft source height for ranking. A client that already asked for a
// height keeps it, and a height cap (MaxHeight) stays a cap.
func (a *App) applyViewerPreferredQuality(ctx context.Context, caps core.ClientCaps, viewer *core.Viewer) core.ClientCaps {
	if viewer == nil || a.trackprefs == nil || caps.PreferredSourceHeight > 0 || caps.Download {
		return caps
	}
	rules, err := a.trackprefs.GetRules(ctx, viewer.ID)
	if err != nil {
		return caps
	}
	height := rules.PreferredSourceHeight()
	if height <= 0 || (caps.MaxHeight > 0 && height >= caps.MaxHeight) {
		return caps
	}
	caps.PreferredSourceHeight, caps.ViewerPreferredHeight = height, true
	return caps
}

// selfServicePortal implements admin.SelfService.
type selfServicePortal struct{ a *App }

// selfServiceFields maps each field a viewer may send to its setting key.
var selfServiceFields = map[string]string{
	"hiddenLibraries":     selfservice.KeyLibraries,
	"libraryOrder":        selfservice.KeyLibraries,
	"hiddenRows":          selfservice.KeyHome,
	"audioLanguages":      selfservice.KeyLanguages,
	"subtitleLanguages":   selfservice.KeyLanguages,
	"subtitleMode":        selfservice.KeyLanguages,
	"preferredQuality":    selfservice.KeyQuality,
	"useAutomatic":        selfservice.KeyQuality,
	"maxContentRating":    selfservice.KeyRating,
	"bedtime":             selfservice.KeyBedtime,
	"allowedHours":        selfservice.KeyBedtime,
	"blockedGenres":       selfservice.KeyBlocked,
	"blockedKeywords":     selfservice.KeyBlocked,
	"liveTV":              selfservice.KeyLiveTV,
	"personalChannel":     selfservice.KeyLiveTV,
	"personalChannelName": selfservice.KeyLiveTV,
	"catalogueHides":      selfservice.KeyCatalogue,
}

// selfServiceEdit is a viewer's partial change; fields says which are set.
type selfServiceEdit struct {
	HiddenLibraries     []int64                 `json:"hiddenLibraries"`
	LibraryOrder        []int64                 `json:"libraryOrder"`
	HiddenRows          []string                `json:"hiddenRows"`
	AudioLanguages      []string                `json:"audioLanguages"`
	SubtitleLanguages   []string                `json:"subtitleLanguages"`
	SubtitleMode        string                  `json:"subtitleMode"`
	PreferredQuality    string                  `json:"preferredQuality"`
	UseAutomatic        []string                `json:"useAutomatic"`
	MaxContentRating    string                  `json:"maxContentRating"`
	Bedtime             *parentBedtime          `json:"bedtime"`
	AllowedHours        []int                   `json:"allowedHours"`
	BlockedGenres       []string                `json:"blockedGenres"`
	BlockedKeywords     []string                `json:"blockedKeywords"`
	LiveTV              bool                    `json:"liveTV"`
	PersonalChannel     bool                    `json:"personalChannel"`
	PersonalChannelName string                  `json:"personalChannelName"`
	CatalogueHides      []core.LibraryExclusion `json:"catalogueHides"`
}

// selfServiceLibrary is one library on the viewer's list.
type selfServiceLibrary struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Adult  bool   `json:"adult,omitempty"`
	Hidden bool   `json:"hidden"`
	// OwnerOnly is an adult library the owner has not turned on for the
	// viewer: shown off, and only the owner can turn it on.
	OwnerOnly bool `json:"ownerOnly,omitempty"`
}

// selfServiceAdultLibrary is one adult library on the owner's page.
type selfServiceAdultLibrary struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
}

// selfServiceState is everything one request reads about the viewer.
type selfServiceState struct {
	user    *core.User
	allowed *core.User
	kid     bool
	doc     selfservice.Document
	policy  safety.Policy
	rules   trackprefs.Rules
	live    *livetv.Policy
}

func (m selfServicePortal) load(ctx context.Context, viewerID int64) (*selfServiceState, error) {
	a := m.a
	u, err := a.users.User(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, core.ErrNotFound
	}
	st := &selfServiceState{user: u, allowed: u}
	if active, err := a.users.ActiveUser(ctx, viewerID); err == nil && active != nil {
		// The access snapshot fills in a Plex share's libraries.
		st.allowed = active
	}
	if a.safety != nil {
		st.policy = a.safety.Get(viewerID)
	}
	st.kid = !u.IsOwner && st.policy.KidProfile
	if st.doc, _, err = a.selfServiceStore().Get(ctx, viewerID); err != nil {
		return nil, err
	}
	st.rules = trackprefs.Default()
	if a.trackprefs != nil {
		if st.rules, err = a.trackprefs.GetRules(ctx, viewerID); err != nil {
			return nil, err
		}
	}
	if a.livetv != nil && a.livetv.Enabled() {
		p, err := a.livetv.Policy(ctx, viewerID)
		if err != nil {
			return nil, err
		}
		st.live = &p
	}
	return st, nil
}

// restricted reports, per setting key, whether the owner's current value
// limits the viewer. It decides the default lock; see the file comment.
// Catalogue rules never count: a viewer's own rules only hide more.
func (st *selfServiceState) restricted() map[string]bool {
	return map[string]bool{
		selfservice.KeyQuality: st.rules.MaxHeight != 0,
		selfservice.KeyRating:  strings.TrimSpace(st.user.MaxContentRating) != "",
		selfservice.KeyBedtime: st.policy.Bedtime != nil || len(st.policy.AllowedHours) > 0,
		selfservice.KeyBlocked: len(st.policy.BlockedGenres) > 0 || len(st.policy.BlockedKeywords) > 0,
		selfservice.KeyLiveTV:  st.live != nil && st.live.Disabled,
	}
}

func (st *selfServiceState) locked(key string, restricted map[string]bool) bool {
	if st.user.IsOwner {
		return false
	}
	// A height cap the owner set is a cap, never the viewer's to lift.
	if key == selfservice.KeyQuality && st.rules.MaxHeight != 0 {
		return true
	}
	return st.doc.Locked(key, restricted[key])
}

func nonNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func (m selfServicePortal) Settings(ctx context.Context, viewerID int64) (any, error) {
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	return m.reply(ctx, st)
}

func (m selfServicePortal) reply(ctx context.Context, st *selfServiceState) (any, error) {
	keys := selfservice.KeysFor(st.kid)
	restricted := st.restricted()
	locks := make(map[string]bool, len(keys))
	settings := map[string]any{}
	for _, key := range keys {
		locks[key] = st.locked(key, restricted)
		switch key {
		case selfservice.KeyLibraries:
			settings["hiddenLibraries"] = nonNil(st.doc.HiddenLibraries)
			settings["libraryOrder"] = nonNil(st.doc.LibraryOrder)
		case selfservice.KeyHome:
			settings["hiddenRows"] = nonNil(st.doc.HiddenRows)
		case selfservice.KeyLanguages:
			settings["audioLanguages"] = nonNil(st.rules.AudioLanguages)
			settings["subtitleLanguages"] = nonNil(st.rules.SubtitleLanguages)
			settings["subtitleMode"] = st.rules.SubtitleMode
		case selfservice.KeyQuality:
			quality := st.rules.PreferredQuality
			if quality == "" {
				quality = "auto"
			}
			settings["preferredQuality"] = quality
		case selfservice.KeyRating:
			settings["maxContentRating"] = st.user.MaxContentRating
		case selfservice.KeyBedtime:
			var bedtime *parentBedtime
			if b := st.policy.Bedtime; b != nil {
				bedtime = &parentBedtime{Time: b.Time, WeekendTime: b.WeekendTime, WakeTime: b.WakeTime, Days: slices.Clone(b.Days), Timezone: b.Timezone}
			}
			settings["bedtime"] = bedtime
			settings["allowedHours"] = nonNil(st.policy.AllowedHours)
		case selfservice.KeyBlocked:
			settings["blockedGenres"] = nonNil(st.policy.BlockedGenres)
			settings["blockedKeywords"] = nonNil(st.policy.BlockedKeywords)
		case selfservice.KeyLiveTV:
			if st.live != nil {
				settings["liveTV"] = !st.live.Disabled
				personal, name := true, ""
				if p := st.live.Personal; p != nil {
					personal = p.Enabled == nil || *p.Enabled
					name = p.Name
				}
				settings["personalChannel"] = personal
				settings["personalChannelName"] = name
			}
		case selfservice.KeyCatalogue:
			settings["catalogueHides"] = nonNil(st.doc.HideRules)
		}
	}
	body := map[string]any{
		"kid": st.kid, "keys": keys, "locks": locks, "settings": settings,
		"rowKinds": m.a.selfServiceStore().OfferedRowKinds(st.user.ID, st.doc.HiddenRows), "timezone": st.policy.Timezone,
	}
	body["qualityCapped"] = st.rules.MaxHeight != 0
	body["versionChoices"] = m.a.versionChoices(ctx, st)
	libraries, err := m.libraries(ctx, st)
	if err != nil {
		return nil, err
	}
	body["libraries"] = libraries
	body["maxHideRules"] = selfservice.MaxHideRules
	if !st.kid {
		body["liveTVAvailable"] = st.live != nil
	}
	return body, nil
}

// libraries lists the libraries the viewer may open, in their own order.
func (m selfServicePortal) libraries(ctx context.Context, st *selfServiceState) ([]selfServiceLibrary, error) {
	out := []selfServiceLibrary{}
	if m.a.libraries == nil {
		return out, nil
	}
	libs, err := m.a.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	adult := m.a.adultLibraries(ctx)
	for _, lib := range libs {
		if lib.Hidden || !st.allowed.AllowsLibrary(lib.ID) {
			continue
		}
		id := int64(lib.ID)
		isAdult := adult[lib.ID]
		if isAdult && st.kid {
			continue // a Kids account never learns of an adult library
		}
		out = append(out, selfServiceLibrary{
			ID: id, Name: lib.Name, Adult: isAdult, Hidden: st.doc.HiddenLibrary(id, isAdult),
			OwnerOnly: isAdult && !slices.Contains(st.doc.AdultLibraries, id),
		})
	}
	return selfservice.Arrange(out, func(l selfServiceLibrary) int64 { return l.ID }, nil, st.doc.LibraryOrder), nil
}

// cleanTerms trims a viewer's blocked genres or keywords and drops blanks
// and repeats.
func cleanTerms(values []string) ([]string, error) {
	if len(values) > 100 {
		return nil, admin.SelfServiceInvalid("Use at most 100 entries.")
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || slices.ContainsFunc(out, func(v string) bool { return strings.EqualFold(v, value) }) {
			continue
		}
		if utf8.RuneCountInString(value) > 64 || strings.ContainsRune(value, 0) {
			return nil, admin.SelfServiceInvalid("Each entry must be at most 64 characters.")
		}
		out = append(out, value)
	}
	return out, nil
}

func (m selfServicePortal) SaveSettings(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error) {
	return m.save(ctx, viewerID, fields, false)
}

// ownerOwnFields are the viewer's own choices the owner may also change on
// their console page. The other settings have their own console controls.
var ownerOwnFields = map[string]bool{
	"hiddenLibraries": true, "libraryOrder": true, "hiddenRows": true,
	"preferredQuality": true, "useAutomatic": true, "catalogueHides": true,
}

// save applies a partial change from the viewer, or from the owner, whom
// locks do not stop.
func (m selfServicePortal) save(ctx context.Context, viewerID int64, fields map[string]json.RawMessage, owner bool) (any, error) {
	a := m.a
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	if st.user.IsOwner {
		return nil, admin.SelfServiceInvalid("The server owner changes these settings in the console.")
	}
	restricted := st.restricted()
	// Check every field before changing anything: one refused field saves
	// nothing.
	touched := map[string]bool{}
	for field := range fields {
		key, ok := selfServiceFields[field]
		if !ok {
			return nil, admin.SelfServiceInvalid("Only your own settings can be changed here.")
		}
		if !selfservice.Allowed(key, st.kid) {
			return nil, admin.SelfServiceLocked("A parent or the server owner manages this setting.")
		}
		if !owner && st.locked(key, restricted) {
			return nil, admin.SelfServiceLocked("Set by the server owner.")
		}
		if owner && field == "preferredQuality" && st.rules.MaxHeight != 0 {
			return nil, admin.SelfServiceInvalid("A quality cap is set for this viewer.")
		}
		touched[key] = true
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	var e selfServiceEdit
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, admin.SelfServiceInvalid("Check your settings and try again.")
	}
	has := func(field string) bool {
		_, ok := fields[field]
		return ok
	}

	// The locks stay as they are now: see the file comment.
	doc := st.doc
	doc.Materialize(restricted)

	if touched[selfservice.KeyLibraries] {
		libs, err := m.libraries(ctx, st)
		if err != nil {
			return nil, err
		}
		known := make(map[int64]bool, len(libs))
		for _, lib := range libs {
			known[lib.ID] = true
		}
		keep := func(ids []int64) []int64 {
			return slices.DeleteFunc(selfservice.CleanIDs(ids), func(id int64) bool { return !known[id] })
		}
		if has("hiddenLibraries") {
			// An adult library the owner has not turned on stays hidden
			// whatever this list says.
			doc.HiddenLibraries = keep(e.HiddenLibraries)
		}
		if has("libraryOrder") {
			doc.LibraryOrder = keep(e.LibraryOrder)
		}
	}
	if touched[selfservice.KeyHome] {
		for _, kind := range e.HiddenRows {
			if !selfservice.ValidRowKind(kind) {
				return nil, admin.SelfServiceInvalid("Choose rows from the list.")
			}
		}
		doc.HiddenRows = e.HiddenRows
	}
	if has("subtitleMode") {
		// On, off or forced only: subtitle styles and burn-in stay the
		// owner's, since they can force a conversion.
		switch e.SubtitleMode {
		case "off", "forced-only", "foreign-only", "always":
		default:
			return nil, admin.SelfServiceInvalid("Choose when subtitles show from the list.")
		}
	}
	if has("preferredQuality") {
		if _, ok := trackprefs.QualityHeight(e.PreferredQuality); !ok {
			return nil, admin.SelfServiceInvalid("Choose a quality from the list.")
		}
	}
	if has("maxContentRating") {
		e.MaxContentRating = strings.TrimSpace(e.MaxContentRating)
		if e.MaxContentRating != "" && contentrating.LevelOf(e.MaxContentRating) == contentrating.Unrated {
			return nil, admin.SelfServiceInvalid("Choose a rating from the list.")
		}
	}
	if touched[selfservice.KeyBlocked] {
		if e.BlockedGenres, err = cleanTerms(e.BlockedGenres); err != nil {
			return nil, err
		}
		if e.BlockedKeywords, err = cleanTerms(e.BlockedKeywords); err != nil {
			return nil, err
		}
	}
	if touched[selfservice.KeyLiveTV] {
		if st.live == nil {
			return nil, admin.SelfServiceInvalid("Live TV is not available.")
		}
		e.PersonalChannelName = strings.TrimSpace(e.PersonalChannelName)
		if utf8.RuneCountInString(e.PersonalChannelName) > 80 {
			return nil, admin.SelfServiceInvalid("Use at most 80 characters for the channel name.")
		}
	}
	if touched[selfservice.KeyCatalogue] {
		if a.catalog == nil {
			return nil, admin.SelfServiceInvalid("Catalogue rules are not available.")
		}
		e.CatalogueHides = core.NormalizeLibraryRules(nonNil(e.CatalogueHides))
		for i := range e.CatalogueHides {
			e.CatalogueHides[i].Action = "hide"
		}
		if err := catalog.ValidateViewerHides(e.CatalogueHides); err != nil {
			return nil, admin.SelfServiceInvalid(upperFirstText(err.Error()) + ".")
		}
		if err := a.catalog.RecordViewerHideInputs(ctx, e.CatalogueHides); err != nil {
			return nil, err
		}
		doc.HideRules = e.CatalogueHides
	}

	// The rating is on the user record; write it before the languages, which
	// that record mirrors.
	if has("maxContentRating") && e.MaxContentRating != st.user.MaxContentRating {
		u := *st.user
		u.MaxContentRating = e.MaxContentRating
		if err := a.users.UpdateUser(ctx, u); err != nil {
			return nil, err
		}
	}
	if has("useAutomatic") {
		if err := a.clearVersionChoices(ctx, st, e.UseAutomatic); err != nil {
			return nil, err
		}
	}
	if touched[selfservice.KeyLanguages] || has("preferredQuality") {
		if a.trackprefs == nil {
			return nil, admin.SelfServiceInvalid("Audio and subtitle settings are not available.")
		}
		if err := a.trackprefs.UpdateViewerRules(ctx, viewerID, func(r *trackprefs.Rules) {
			if has("audioLanguages") {
				r.AudioLanguages = nonNil(e.AudioLanguages)
			}
			if has("subtitleLanguages") {
				r.SubtitleLanguages = nonNil(e.SubtitleLanguages)
			}
			if has("subtitleMode") {
				r.SubtitleMode = e.SubtitleMode
			}
			if has("preferredQuality") && r.MaxHeight == 0 {
				// A preference, not a cap: it never forces a conversion.
				// MaxHeight (the owner's cap) keeps this locked.
				r.PreferredQuality = e.PreferredQuality
				if e.PreferredQuality == "auto" {
					r.PreferredQuality = ""
				}
			}
		}); err != nil {
			if errors.Is(err, core.ErrUnauthorized) {
				return nil, err
			}
			return nil, admin.SelfServiceInvalid(upperFirstText(err.Error()) + ".")
		}
	}
	if (touched[selfservice.KeyBedtime] || touched[selfservice.KeyBlocked]) && a.safety != nil {
		if err := a.safety.Patch(ctx, viewerID, func(p *safety.Policy) error {
			if p.KidProfile {
				return errors.New("a parent or the server owner manages this account's limits")
			}
			if has("allowedHours") {
				p.AllowedHours = slices.Clone(e.AllowedHours)
				if len(p.AllowedHours) > 0 {
					p.Bedtime = nil
				}
			}
			if has("bedtime") {
				if e.Bedtime == nil {
					p.Bedtime = nil
				} else {
					if len(e.AllowedHours) > 0 {
						return errors.New("choose a bedtime or allowed hours, not both")
					}
					// The time zone stays the owner's.
					zone := p.Timezone
					if p.Bedtime != nil && p.Bedtime.Timezone != "" {
						zone = p.Bedtime.Timezone
					}
					b := e.Bedtime
					p.Bedtime = &core.Bedtime{Time: b.Time, WeekendTime: b.WeekendTime, WakeTime: b.WakeTime, Days: slices.Clone(b.Days), Timezone: zone}
				}
			}
			if has("blockedGenres") {
				p.BlockedGenres = e.BlockedGenres
			}
			if has("blockedKeywords") {
				p.BlockedKeywords = e.BlockedKeywords
			}
			return nil
		}); err != nil {
			return nil, admin.SelfServiceInvalid(upperFirstText(err.Error()) + ".")
		}
	}
	if touched[selfservice.KeyLiveTV] {
		p := *st.live
		p.UserID = viewerID
		if has("liveTV") {
			p.Disabled = !e.LiveTV
		}
		if has("personalChannel") || has("personalChannelName") {
			personal := livetv.PersonalPolicy{}
			if p.Personal != nil {
				personal = *p.Personal
			}
			if has("personalChannel") {
				on := e.PersonalChannel
				personal.Enabled = &on
			}
			if has("personalChannelName") {
				personal.Name = e.PersonalChannelName
			}
			p.Personal = &personal
		}
		if err := a.livetv.SavePolicy(ctx, p); err != nil {
			return nil, err
		}
	}
	// Always stored: it keeps the locks as they were before this change.
	if err := a.selfServiceStore().Put(ctx, viewerID, doc); err != nil {
		return nil, err
	}
	if touched[selfservice.KeyCatalogue] {
		if err := a.catalog.ReloadViewerHides(ctx, viewerID); err != nil {
			return nil, err
		}
	}
	return m.Settings(ctx, viewerID)
}

func (m selfServicePortal) OwnerSettings(ctx context.Context, viewerID int64) (any, error) {
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	reply := m.ownerReply(ctx, st)
	if !st.user.IsOwner {
		if reply["own"], err = m.reply(ctx, st); err != nil {
			return nil, err
		}
	}
	return reply, nil
}

func (m selfServicePortal) ownerReply(ctx context.Context, st *selfServiceState) map[string]any {
	restricted := st.restricted()
	locks := make(map[string]bool, len(selfservice.Keys))
	for _, key := range selfservice.Keys {
		locks[key] = st.doc.Locked(key, restricted[key])
	}
	adult := []selfServiceAdultLibrary{}
	if m.a.libraries != nil {
		ids := m.a.adultLibraries(ctx)
		if libs, err := m.a.libraries.List(ctx); err == nil {
			for _, lib := range libs {
				if !ids[lib.ID] || !st.allowed.AllowsLibrary(lib.ID) {
					continue
				}
				id := int64(lib.ID)
				adult = append(adult, selfServiceAdultLibrary{ID: id, Name: lib.Name, Enabled: slices.Contains(st.doc.AdultLibraries, id)})
			}
		}
	}
	return map[string]any{
		"owner": st.user.IsOwner, "kid": st.kid, "keys": selfservice.Keys,
		"viewerKeys": selfservice.KeysFor(st.kid), "locks": locks, "adultLibraries": adult,
	}
}

func (m selfServicePortal) SaveOwnerSettings(ctx context.Context, viewerID int64, fields map[string]json.RawMessage) (any, error) {
	own, rest := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	for field, raw := range fields {
		if ownerOwnFields[field] {
			own[field] = raw
		} else {
			rest[field] = raw
		}
	}
	if len(own) > 0 {
		if _, err := m.save(ctx, viewerID, own, true); err != nil {
			return nil, err
		}
		if len(rest) == 0 {
			return m.OwnerSettings(ctx, viewerID)
		}
	}
	fields = rest
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return nil, err
	}
	doc := st.doc
	doc.Materialize(st.restricted())
	for field, raw := range fields {
		switch field {
		case "locks":
			var locks map[string]bool
			if err := json.Unmarshal(raw, &locks); err != nil {
				return nil, admin.SelfServiceInvalid("Choose which settings to lock.")
			}
			for key, locked := range locks {
				if !slices.Contains(selfservice.Keys, key) {
					return nil, admin.SelfServiceInvalid("Unknown setting " + key + ".")
				}
				doc.Locks[key] = locked
			}
		case "adultLibraries":
			var ids []int64
			if err := json.Unmarshal(raw, &ids); err != nil {
				return nil, admin.SelfServiceInvalid("Choose adult libraries from the list.")
			}
			adult := m.a.adultLibraries(ctx)
			enabled := slices.DeleteFunc(selfservice.CleanIDs(ids), func(id int64) bool { return !adult[core.LibraryID(id)] })
			// A library the owner turns on shows for the viewer, even if
			// they hid it before.
			doc.HiddenLibraries = slices.Clone(doc.HiddenLibraries)
			for _, id := range enabled {
				if !slices.Contains(doc.AdultLibraries, id) {
					doc.HiddenLibraries = slices.DeleteFunc(doc.HiddenLibraries, func(hidden int64) bool { return hidden == id })
				}
			}
			doc.AdultLibraries = enabled
		default:
			return nil, admin.SelfServiceInvalid("That setting cannot be changed here.")
		}
	}
	if err := m.a.selfServiceStore().Put(ctx, viewerID, doc); err != nil {
		return nil, err
	}
	return m.OwnerSettings(ctx, viewerID)
}

// OwnerRestricted locks each of keys whose value now restricts the viewer.
// The owner's console routes call it after saving a rating limit, a bedtime
// or allowed hours, blocked genres or keywords, or Live TV off, so a viewer
// can never undo a limit the owner just set. The owner can unlock it again.
func (m selfServicePortal) OwnerRestricted(ctx context.Context, viewerID int64, keys ...string) error {
	st, err := m.load(ctx, viewerID)
	if err != nil {
		return err
	}
	if st.user.IsOwner {
		return nil
	}
	doc := st.doc
	doc.Locks = maps.Clone(doc.Locks)
	if !doc.LockRestricted(st.restricted(), keys...) {
		return nil
	}
	return m.a.selfServiceStore().Put(ctx, viewerID, doc)
}

// selfServicePolicyID is the viewer id of an owner's PUT to prefix{id}.
func selfServicePolicyID(r *http.Request, prefix string) (int64, bool) {
	if r.Method != http.MethodPut {
		return 0, false
	}
	rest, ok := strings.CutPrefix(strings.TrimSuffix(r.URL.Path, "/"), prefix)
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

// selfServiceStatus remembers the status an owner route wrote.
type selfServiceStatus struct {
	http.ResponseWriter
	status int
}

func (w *selfServiceStatus) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *selfServiceStatus) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *selfServiceStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// selfServiceOwnerLocks wraps an owner policy route: after a successful
// PUT to prefix{id}, changed reports which settings the owner changed, and
// those that now restrict the viewer lock.
func (a *App) selfServiceOwnerLocks(prefix string, snapshot func(context.Context, int64) any, changed func(before, after any) []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := selfServicePolicyID(r, prefix)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			before := snapshot(r.Context(), id)
			rec := &selfServiceStatus{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			if rec.status >= http.StatusMultipleChoices {
				return
			}
			ctx := context.WithoutCancel(r.Context())
			if keys := changed(before, snapshot(ctx, id)); len(keys) > 0 {
				if err := (selfServicePortal{a}).OwnerRestricted(ctx, id, keys...); err != nil {
					a.log.Warn("self-service: lock after owner change", "viewer_id", id, "err", err)
				}
			}
		})
	}
}

// selfServiceSafetyLocks is selfServiceOwnerLocks for the safety policy.
func (a *App) selfServiceSafetyLocks(next http.Handler) http.Handler {
	return a.selfServiceOwnerLocks("/", func(_ context.Context, id int64) any {
		if a.safety == nil {
			return safety.Policy{}
		}
		return a.safety.Get(id)
	}, func(before, after any) []string {
		b, _ := before.(safety.Policy)
		n, _ := after.(safety.Policy)
		var keys []string
		if !sameJSON(b.Bedtime, n.Bedtime) || !slices.Equal(b.AllowedHours, n.AllowedHours) {
			keys = append(keys, selfservice.KeyBedtime)
		}
		if !slices.Equal(b.BlockedGenres, n.BlockedGenres) || !slices.Equal(b.BlockedKeywords, n.BlockedKeywords) {
			keys = append(keys, selfservice.KeyBlocked)
		}
		return keys
	})(next)
}

// selfServiceLiveTVLocks is selfServiceOwnerLocks for Live TV policies.
func (a *App) selfServiceLiveTVLocks(next http.Handler) http.Handler {
	return a.selfServiceOwnerLocks("/policies/", func(ctx context.Context, id int64) any {
		if a.livetv == nil {
			return false
		}
		p, err := a.livetv.Policy(ctx, id)
		return err == nil && p.Disabled
	}, func(before, after any) []string {
		if before != after {
			return []string{selfservice.KeyLiveTV}
		}
		return nil
	})(next)
}

func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && string(x) == string(y)
}

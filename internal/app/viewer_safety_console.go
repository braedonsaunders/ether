package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
)

// The console's kids account, watch time and player messages, mounted at
// /ether/api/safety/viewers (the Viewers permission area).

func writeSafetyJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func safetyError(w http.ResponseWriter, status int, msg string) {
	writeSafetyJSON(w, status, map[string]string{"error": msg})
}

// viewerSafetyDetail is the Limits page's view of one viewer.
type viewerSafetyDetail struct {
	Kids    kidsStatus          `json:"kids"`
	Watch   *safety.WatchStatus `json:"watch,omitempty"`
	Changes []string            `json:"changes,omitempty"`
	// Parents are the viewers linked as this viewer's parents; ParentOf
	// the kids this viewer is a parent of. Links stay while a Kids account
	// is off but grant nothing then.
	Parents  []viewerRef `json:"parents"`
	ParentOf []viewerRef `json:"parentOf"`
}

// streamMessageResult says where a console message went.
type streamMessageResult struct {
	// Streams counts the streams addressed, Shown those whose app shows a
	// message (Jellyfin, Emby, Silo, Vela) and Plex those that cannot.
	Streams int  `json:"streams"`
	Shown   int  `json:"shown"`
	Plex    int  `json:"plex"`
	Stopped int  `json:"stopped"`
	Found   bool `json:"found"`
}

func validStreamMessage(text string) (string, bool) {
	text = strings.TrimSpace(text)
	return text, text != "" && len(text) <= sessions.MaxSessionMessage && utf8.ValidString(text)
}

// sendStreamMessage messages (and with stop, stops) one stream from owner
// Activity. A stop hands the text to Plex as the termination reason.
func (a *App) sendStreamMessage(ctx context.Context, actorID int64, s *core.PlaySession, text string, stop bool) streamMessageResult {
	out := streamMessageResult{Streams: 1, Found: true}
	var reached []frontend.Session
	if stop {
		// Stop first: Jellyfin Web would close a message shown before it.
		if a.frontends != nil && a.frontends.broker != nil {
			reached = a.frontends.broker.PlaybackSessions(s.ID)
		}
		if err := a.stopThenMessage(ctx, s.ID, s.UserID, actorID, text, "message", func() error {
			return a.stopOwnerSessionWithReason(ctx, s.ID, text)
		}); err == nil {
			out.Stopped = 1
		}
	} else {
		reached = a.messagePlayback(ctx, s.ID, s.UserID, actorID, text, "message", false)
	}
	plex := string(s.Client.Protocol) == "plex"
	shown := false
	for _, r := range reached {
		if string(r.Protocol) == "plex" {
			plex = true
		} else {
			shown = true
		}
	}
	if plex {
		out.Plex = 1
	} else if shown {
		out.Shown = 1
	}
	return out
}

// messageStream is the Activity action: one stream by its playback ID.
func (a *App) messageStream(ctx context.Context, actorID int64, id, text string, stop bool) streamMessageResult {
	s, ok := (ownerPlayback{Playback: a.playback, app: a}).Session(id)
	if !ok || s == nil {
		return streamMessageResult{}
	}
	return a.sendStreamMessage(ctx, actorID, s, text, stop)
}

// messageViewer messages every stream of one viewer.
func (a *App) messageViewer(ctx context.Context, actorID, viewerID int64, text string, stop bool) streamMessageResult {
	out := streamMessageResult{Found: true}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).Sessions() {
		if s == nil || s.UserID != viewerID {
			continue
		}
		r := a.sendStreamMessage(ctx, actorID, s, text, stop)
		out.Streams += r.Streams
		out.Shown += r.Shown
		out.Plex += r.Plex
		out.Stopped += r.Stopped
	}
	return out
}

// consoleMessageSession is owner Activity's "Send message" on one stream.
func (a *App) consoleMessageSession(ctx context.Context, id, message string, stop bool) (any, bool, error) {
	text, valid := validStreamMessage(message)
	if !valid {
		return nil, false, errors.New("write a message of 1 to 4096 characters")
	}
	result := a.messageStream(ctx, a.consoleActorID(ctx), id, text, stop)
	return result, result.Found, nil
}

func (a *App) consoleActorID(ctx context.Context) int64 {
	if a.users == nil {
		return 0
	}
	if owner, err := a.users.Owner(ctx); err == nil && owner != nil {
		return owner.ID
	}
	return 0
}

func (a *App) viewerSafetyHandler() http.Handler {
	m := &route.Mux{}
	viewerID := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			safetyError(w, http.StatusBadRequest, "invalid viewer")
			return 0, false
		}
		return id, true
	}
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			safetyError(w, http.StatusBadRequest, "invalid request")
			return false
		}
		return true
	}
	detail := func(w http.ResponseWriter, r *http.Request, id int64, changes []string) {
		u, p, kids, err := a.kidsStatusOf(r.Context(), id)
		if errors.Is(err, core.ErrNotFound) {
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		}
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read the viewer's limits")
			return
		}
		out := viewerSafetyDetail{Kids: kids, Changes: changes, Parents: []viewerRef{}, ParentOf: []viewerRef{}}
		if !u.IsOwner {
			if watch, err := a.safety.WatchStatus(r.Context(), id, p, time.Now()); err == nil {
				out.Watch = &watch
			}
			parents, kidsOf, err := a.parentLinks(r.Context(), id)
			if err != nil {
				safetyError(w, http.StatusInternalServerError, "could not read the viewer's parents")
				return
			}
			out.Parents, out.ParentOf = parents, kidsOf
		}
		writeSafetyJSON(w, http.StatusOK, out)
	}
	// Which viewers are kids accounts, for the viewer list badges.
	m.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		users, err := a.users.Users(r.Context())
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read viewers")
			return
		}
		adult, err := a.adultLibraries(r.Context())
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read libraries")
			return
		}
		kids, err := a.kidsLibraries(r.Context(), false)
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read libraries")
			return
		}
		policies := a.safety.All()
		states := map[string]string{}
		for i := range users {
			u := &users[i]
			if state := evaluateKids(u, policies[u.ID], adult, kids).State; state != kidsStateOff {
				states[strconv.FormatInt(u.ID, 10)] = state
			}
		}
		writeSafetyJSON(w, http.StatusOK, map[string]any{"viewers": states})
	})
	m.HandleFunc("GET /{id}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := viewerID(w, r); ok {
			detail(w, r, id, nil)
		}
	})
	m.HandleFunc("POST /{id}/kids", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		// enabled:false with undo:true also takes back the switch's other
		// settings; without undo only the kids tag goes.
		// age is the age group whose defaults fill in: preschool, family
		// (the default) or teens. Empty keeps the viewer's current one.
		// timeZone is the console's own zone (the owner's browser): a viewer
		// without one takes it when the switch turns on, so bedtime and the
		// daily reset follow the family's clock rather than a UTC server's.
		// A viewer without a weekend choice gets its zone's country's
		// weekend; undo takes that back while it is unchanged.
		var body struct {
			Enabled  bool   `json:"enabled"`
			Undo     bool   `json:"undo"`
			Age      string `json:"age"`
			TimeZone string `json:"timeZone"`
		}
		if !decode(w, r, &body) {
			return
		}
		if body.Age != "" && !slices.Contains(safety.KidsAgeGroups, body.Age) {
			safetyError(w, http.StatusBadRequest, "unknown age group")
			return
		}
		var changes []string
		var err error
		if body.Enabled {
			changes, err = a.applyKids(r.Context(), id, body.Age)
			if err == nil {
				var zoned bool
				if zoned, err = a.prefillKidsTimezone(r.Context(), id, body.TimeZone, time.Now()); zoned {
					changes = append(changes, "timezone")
				}
			}
			if err == nil {
				// After the time zone: the weekend follows the viewer's zone.
				var weekend bool
				if weekend, err = a.prefillKidsWeekend(r.Context(), id, body.TimeZone); weekend {
					changes = append(changes, "weekend")
				}
			}
		} else {
			changes, err = a.undoKids(r.Context(), id, body.Undo, body.TimeZone)
		}
		switch {
		case errors.Is(err, core.ErrNotFound):
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		case errors.Is(err, errKidsOwner):
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		}
		if changes == nil {
			changes = []string{}
		}
		detail(w, r, id, changes)
	})
	// The viewers who may change this Kids account's watch time, bedtime
	// and messages from their own account page. The list replaces the old
	// one; see setParents for the rules.
	m.HandleFunc("PUT /{id}/parents", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Parents []int64 `json:"parents"`
		}
		if !decode(w, r, &body) {
			return
		}
		var rule parentRuleError
		switch err := a.setParents(r.Context(), id, body.Parents); {
		case errors.Is(err, core.ErrNotFound):
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		case errors.As(err, &rule):
			safetyError(w, http.StatusBadRequest, rule.msg)
			return
		case err != nil:
			safetyError(w, http.StatusInternalServerError, "could not save the parents")
			return
		}
		detail(w, r, id, nil)
	})
	m.HandleFunc("POST /{id}/bonus", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Minutes int `json:"minutes"`
		}
		if !decode(w, r, &body) {
			return
		}
		u, err := a.users.User(r.Context(), id)
		if err != nil || u == nil {
			safetyError(w, http.StatusNotFound, "no such viewer")
			return
		}
		if u.IsOwner {
			safetyError(w, http.StatusBadRequest, "the owner has no watch time limit")
			return
		}
		watch, err := a.safety.GrantBonus(r.Context(), id, a.safety.Get(id), body.Minutes, time.Now())
		if err != nil {
			safetyError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeSafetyJSON(w, http.StatusOK, watch)
	})
	m.HandleFunc("POST /{id}/message", func(w http.ResponseWriter, r *http.Request) {
		id, ok := viewerID(w, r)
		if !ok {
			return
		}
		var body struct {
			Message string `json:"message"`
			Stop    bool   `json:"stop"`
		}
		if !decode(w, r, &body) {
			return
		}
		text, valid := validStreamMessage(body.Message)
		if !valid {
			safetyError(w, http.StatusBadRequest, "write a message of 1 to 4096 characters")
			return
		}
		writeSafetyJSON(w, http.StatusOK, a.messageViewer(r.Context(), a.consoleActorID(r.Context()), id, text, body.Stop))
	})
	// Suggested titles for the Kids libraries: catalogue titles with a kids
	// genre, rated at most the age group's limit, not for adults and not
	// tagged kids yet, most popular first. ?type=movie|show, age (default
	// family), offset and limit (at most 500). It only lists: the owner
	// picks titles and tags them with the bulk tag route.
	m.HandleFunc("GET /kids/suggestions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		typ := core.MediaType(q.Get("type"))
		if typ != core.TypeMovie && typ != core.TypeShow {
			safetyError(w, http.StatusBadRequest, "type must be movie or show")
			return
		}
		age := q.Get("age")
		if age != "" && !slices.Contains(safety.KidsAgeGroups, age) {
			safetyError(w, http.StatusBadRequest, "unknown age group")
			return
		}
		age = safety.NormalizeKidsAge(age)
		bounds := map[string]int{"offset": 0, "limit": 100}
		for field := range bounds {
			if raw := q.Get(field); raw != "" {
				n, err := strconv.Atoi(raw)
				if err != nil || n < 0 || (field == "limit" && (n == 0 || n > catalog.MaxKidsSuggestions)) {
					safetyError(w, http.StatusBadRequest, "invalid page bounds")
					return
				}
				bounds[field] = n
			}
		}
		if a.catalog == nil {
			safetyError(w, http.StatusServiceUnavailable, "the catalogue is unavailable")
			return
		}
		rating := safety.KidsDefaultsFor(age).Rating
		page, err := a.catalog.KidsSuggestions(r.Context(), catalog.KidsSuggestionQuery{
			Type: typ, MaxRating: rating, Tag: kidsTag, Offset: bounds["offset"], Limit: bounds["limit"],
		})
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read the catalogue")
			return
		}
		items := make([]admin.TitleCard, 0, len(page.Items))
		for _, t := range page.Items {
			items = append(items, admin.CardFor(t))
		}
		next := bounds["offset"] + len(page.Items)
		writeSafetyJSON(w, http.StatusOK, map[string]any{
			"items": items, "total": page.Total, "hasMore": next < page.Total, "nextOffset": next,
			"age": age, "rating": rating, "tag": kidsTag,
		})
	})
	// The owner marks a library for adults (true), not for adults (false),
	// or returns it to detection (null).
	m.HandleFunc("PUT /libraries/{lib}/adult", func(w http.ResponseWriter, r *http.Request) {
		lib, err := strconv.ParseInt(r.PathValue("lib"), 10, 64)
		if err != nil || lib <= 0 {
			safetyError(w, http.StatusBadRequest, "invalid library")
			return
		}
		var body struct {
			Adult *bool `json:"adult"`
		}
		if !decode(w, r, &body) {
			return
		}
		if err := a.markAdultLibrary(r.Context(), core.LibraryID(lib), body.Adult); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				safetyError(w, http.StatusNotFound, "no such library")
				return
			}
			safetyError(w, http.StatusInternalServerError, "could not save")
			return
		}
		adult, err := a.adultLibraries(r.Context())
		if err != nil {
			safetyError(w, http.StatusInternalServerError, "could not read libraries")
			return
		}
		writeSafetyJSON(w, http.StatusOK, map[string]any{"adultLibraries": adult})
	})
	return m
}

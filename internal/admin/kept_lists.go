package admin

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

var (
	errListID       = errors.New("no such list")
	errListRevision = errors.New("more titles wait")
)

// maxListFirst bounds how many first titles a choice counts: a collection has no more.
const maxListFirst = 5000

// keptLists serves /api/kept-lists: the watchlists and collections whose titles are
// kept. The service checks the caller again.
func (h *Handler) keptLists(r *http.Request, p keep.Principal, path string) (any, error) {
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return h.keptListsRead(r, p)
	}
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	s, ctx := h.deps.Kept, r.Context()
	if r.Method == http.MethodPut || path == "/api/kept-lists/preview" {
		return h.keptListChoice(r, p)
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return nil, errKeptInput
	}
	var out any
	if path == "/api/kept-lists/{id}/answer" {
		var body struct {
			Revision *int64 `json:"revision"`
			Yes      *bool  `json:"yes"`
		}
		if decodeJSON(r, &body) != nil || body.Revision == nil || body.Yes == nil {
			return nil, errKeptInput
		}
		out, err = map[string]any{"answered": true}, s.AnswerList(ctx, p, id, *body.Revision, *body.Yes)
	} else if !EmptyRequestBody(r) {
		return nil, errKeptInput
	} else if r.Method == http.MethodDelete {
		out, err = map[string]any{"off": true}, s.SwitchOffList(ctx, p, id)
	} else {
		var n int
		n, err = s.LetGoOfLeft(ctx, p, id)
		out = map[string]any{"letGo": n}
	}
	switch {
	case errors.Is(err, keep.ErrNotFound):
		err = errListID
	case errors.Is(err, keep.ErrStale):
		err = errListRevision
	}
	return out, err
}

// keptListsRead lists what is kept by list, and what is missing before one can be
// switched on.
func (h *Handler) keptListsRead(r *http.Request, p keep.Principal) (any, error) {
	s := h.deps.Kept
	lists, err := s.Lists(r.Context(), p)
	if err != nil {
		return nil, err
	}
	missing := []keep.ListNeed{}
	if s.ListNeeds != nil {
		found, err := s.ListNeeds(r.Context())
		if err != nil {
			return nil, err
		}
		missing = append(missing, found...)
	}
	rows := make([]map[string]any, 0, len(lists))
	for _, l := range lists {
		rows = append(rows, keptListRow(l))
	}
	return map[string]any{"lists": rows, "missing": missing, "ready": s.ListNeeds != nil && len(missing) == 0}, nil
}

// listShows is how much of a show a list keeps, as a choice takes it.
func listShows(p keep.Policy) map[string]any {
	seasons := "none"
	if p.All {
		seasons = "all"
	}
	return map[string]any{"seasons": seasons, "future": p.Future, "specials": p.Specials}
}

func keptListRow(l keep.List) map[string]any {
	titles := map[string]int{}
	for state, n := range l.Titles {
		titles[string(state)] = n
	}
	out := map[string]any{"id": l.ID, "source": l.Source, "on": l.On, "shows": listShows(l.Shows), "first": l.First, "now": l.Now,
		"revision": l.Revision, "has": l.Had, "titles": titles}
	if l.On && l.SettledAt.IsZero() {
		out["gathering"] = true
	}
	if l.Trouble != keep.ListFine {
		out["trouble"] = string(l.Trouble)
	}
	return out
}

// keptListChoice previews what a choice for a list would begin (POST), or makes it
// (PUT) with the number of titles its preview had.
func (h *Handler) keptListChoice(r *http.Request, p keep.Principal) (any, error) {
	var body struct {
		Source string `json:"source"`
		First  int    `json:"first"`
		Now    bool   `json:"now"`
		Shows  *struct {
			Seasons  any  `json:"seasons"`
			Future   bool `json:"future"`
			Specials bool `json:"specials"`
		} `json:"shows"`
		Seen     *int   `json:"seen"`
		Revision *int64 `json:"revision"`
	}
	put := r.Method == http.MethodPut
	if decodeJSON(r, &body) != nil || body.Source == "" || len(body.Source) > 100 || body.First < 0 || body.First > maxListFirst || body.Now && body.First > 0 ||
		put != (body.Seen != nil) || put && *body.Seen < 0 || !put && body.Revision != nil {
		return nil, errKeptInput
	}
	c := keep.ListChoice{Source: body.Source, First: body.First, Now: body.Now}
	if body.Shows != nil {
		c.Shows = &keep.Policy{Future: body.Shows.Future, Specials: body.Shows.Specials}
		// A list has many shows: a season by its number would be another one of each.
		switch body.Shows.Seasons {
		case "all":
			c.Shows.All = true
		case "none":
		default:
			return nil, errKeptInput
		}
	}
	s, ctx := h.deps.Kept, r.Context()
	if put {
		// Without a revision it is a list that was never switched on.
		if c.Seen, c.Revision = body.Seen, body.Revision; c.Revision == nil {
			c.Revision = new(int64)
		}
		l, err := s.SwitchOnList(ctx, p, c)
		if errors.Is(err, keep.ErrStale) {
			err = errListRevision
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"list": keptListRow(l)}, nil
	}
	v, err := s.PreviewList(ctx, p, c)
	if err != nil {
		return nil, err
	}
	return map[string]any{"titles": v.Titles, "counts": v.Counts, "stopped": v.Stopped,
		"films": map[string]int{"counts": v.Films, "kept": v.FilmsKept, "held": v.FilmsHeld, "waiting": v.FilmsWaiting},
		"shows": map[string]int{"counts": v.Shows, "kept": v.ShowsKept, "unknown": v.ShowsUnknown, "uncounted": v.ShowsUncounted,
			"seasons": v.Seasons, "episodes": v.Episodes, "upcoming": v.Upcoming, "episodesUnknown": v.Unknown},
		"days": v.Days()}, nil
}

// keptStop ends what the caller, every list and requests want of a film, an episode
// or a show (DELETE ?for=all). Another person's wish stays.
func (h *Handler) keptStop(r *http.Request, p keep.Principal, q url.Values) (any, error) {
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || key <= 0 || len(q) != 1 || len(q["for"]) != 1 || q.Get("for") != "all" || !EmptyRequestBody(r) {
		return nil, errKeptInput
	}
	switch key.Kind() {
	case core.KindMovie, core.KindEpisode, core.KindShow:
	default:
		return nil, errKeptKind
	}
	still, err := h.deps.Kept.Stop(r.Context(), p, key)
	return map[string]any{"removed": true, "stillKept": still}, err
}

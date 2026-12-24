package admin

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// maxKeptSeason bounds a season number: shows numbered by year use the year.
const maxKeptSeason = 9999

// maxKeptSeasons bounds the seasons one policy names.
const maxKeptSeasons = 200

// keptPreview tells what a policy would keep of a show, a page of its
// episodes at a time. It reads what is stored and changes nothing.
func (h *Handler) keptPreview(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service: the role
	// layer lets Sources viewers GET under /api/kept.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || key <= 0 || !EmptyRequestBody(r) {
		return nil, errKeptInput
	}
	if key.Kind() != core.KindShow {
		return nil, errKeptShow
	}
	policy, mine, season, page, limit, err := keptPreviewQuery(r)
	if err != nil {
		return nil, err
	}
	of := &policy
	if !mine {
		of = nil
	}
	v, err := h.deps.Kept.Preview(r.Context(), p, key, of, season, page, limit)
	if err != nil {
		return nil, err
	}
	episodes := []any{}
	for _, e := range v.Episodes {
		episodes = append(episodes, keptPreviewEpisode(e, p))
	}
	body := map[string]any{"key": v.Show.Show.String(), "title": v.Show.Title, "at": v.At.UTC(), "ended": v.Show.Ended, "complete": v.Complete,
		"policy": keptPolicy(v.Policy), "order": v.Show.Order, "counts": keptCounts(v.PreviewCounts), "seasons": keptSeasons(v.Seasons),
		"page": page, "limit": limit, "total": v.Total, "episodes": episodes}
	if v.Show.Year != 0 {
		body["year"] = v.Show.Year
	}
	if v.KeepID != 0 {
		body["keepId"], body["revision"] = v.KeepID, v.Revision
	}
	if goes := v.LetGo; goes != nil {
		body["letsGo"] = goes.Episodes
		if goes.Set != "" {
			body["set"] = goes.Set
		}
	}
	if v.Next != nil {
		next := keptPreviewEpisode(*v.Next, p)
		delete(next, "kept")
		body["next"] = next
	}
	return body, nil
}

func keptSeasons(of []keep.PreviewSeason) []any {
	seasons := []any{}
	for _, s := range of {
		m := keptCounts(s.PreviewCounts)
		m["season"], m["chosen"], m["complete"], m["episodes"] = s.Season, s.Chosen, s.Complete, s.Episodes
		if p := s.Progress; p != nil {
			of := map[string]any{"held": p.Held, "wanted": p.Wanted}
			if p.State != "" {
				of["state"] = p.State
			}
			if !p.Until.IsZero() {
				of["until"] = p.Until.UTC()
			}
			m["progress"] = of
		}
		seasons = append(seasons, m)
	}
	return seasons
}

// keptPreviewQuery reads the policy and the page. What is left out is what
// keeping a show starts with: all seasons and what is still to come, no
// specials. mine is false for without=me: what the others want, no policy.
func keptPreviewQuery(r *http.Request) (p keep.Policy, mine bool, season *int, page, limit int, err error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	bad := err != nil
	number := func(name string, low, high, unset int) int {
		if !q.Has(name) {
			return unset
		}
		n, err := strconv.Atoi(q.Get(name))
		bad = bad || err != nil || n < low || n > high
		return n
	}
	for name, v := range q {
		if len(v) != 1 || v[0] == "" || !slices.Contains([]string{"seasons", "future", "since", "specials", "season", "page", "limit", "without"}, name) {
			return p, true, nil, 0, 0, errKeptInput
		}
	}
	if mine = !q.Has("without"); !mine {
		bad = bad || q.Get("without") != "me" || slices.ContainsFunc([]string{"seasons", "future", "since", "specials"}, q.Has)
	}
	p.Future, p.Specials = number("future", 0, 1, 1) == 1, number("specials", 0, 1, 0) == 1
	page, limit = number("page", 1, maxKeptPage, 1), number("limit", 1, 100, 50)
	if q.Has("season") {
		n := number("season", 0, maxKeptSeason, 0)
		season = &n
	}
	switch seasons := q.Get("seasons"); seasons {
	case "", "all":
		p.All = true
	case "none":
	default:
		var chosen []int
		for _, part := range strings.Split(seasons, ",") {
			n, err := strconv.Atoi(part)
			bad = bad || err != nil
			chosen = append(chosen, n)
		}
		bad = !keptChosen(&p, chosen) || bad
	}
	if q.Has("since") {
		bad = !keptSince(&p, q.Get("since")) || bad
	}
	if bad {
		err = errKeptInput
	}
	return p, mine, season, page, limit, err
}

// keptChosen has a policy choose seasons, and reports whether it can.
func keptChosen(p *keep.Policy, seasons []int) bool {
	p.Seasons = slices.Compact(slices.Sorted(slices.Values(seasons)))
	return len(seasons) > 0 && len(seasons) <= maxKeptSeasons && p.Seasons[0] >= 1 && p.Seasons[len(p.Seasons)-1] <= maxKeptSeason
}

func keptSince(p *keep.Policy, since string) (ok bool) {
	at, err := time.Parse(time.RFC3339, since)
	year := at.UTC().Year()
	p.Since = at
	return err == nil && year >= 1 && year <= 9999 && !at.IsZero()
}

func keptPolicy(p keep.Policy) map[string]any {
	out := map[string]any{"seasons": append([]int{}, p.Seasons...), "future": p.Future, "specials": p.Specials}
	if p.All {
		out["seasons"] = "all"
	}
	if p.Future {
		out["since"] = p.Since.UTC()
	}
	return out
}

func keptCounts(c keep.PreviewCounts) map[string]any {
	return map[string]any{"included": c.Included, "upcoming": c.Upcoming, "leftOut": c.LeftOut, "unknown": c.Unknown, "kept": c.Kept}
}

func keptPreviewEpisode(e keep.PreviewEpisode, p keep.Principal) map[string]any {
	out := map[string]any{"key": e.Key.String(), "season": e.Season, "episode": e.Episode, "title": e.Title,
		"state": string(e.State), "why": string(e.By), "aired": e.Aired}
	if e.Absolute > 0 {
		out["absolute"] = e.Absolute
	}
	if e.ID != "" {
		out["id"] = e.ID
	}
	if e.Goes {
		out["goes"] = true
	}
	keptTime(out, "airsAt", e.At())
	if k := e.Kept; k != nil {
		mine, others := p.Mine(k.Reasons)
		kept := map[string]any{"keepId": k.ID, "profile": k.Profile, "mine": mine, "keptByOthers": others, "keptByShow": keep.ShowOf(k.Reasons) != 0}
		if k.Left {
			kept["left"] = true
		}
		if len(k.Rows) > 0 {
			kept["state"], kept["status"] = k.Rows[0].State.String(), k.Rows[0].Status().String()
		}
		out["kept"] = kept
	}
	return out
}

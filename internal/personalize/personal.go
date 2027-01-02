package personalize

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

var _ core.PersonalPicker = (*Engine)(nil)

// Picks reuses home assembly and its item reasons, then applies the effective
// viewer policy again at the boundary. It is intended for background builders.
func (e *Engine) Picks(ctx context.Context, u *core.User, kinds map[string]float64, n int) ([]core.PersonalPick, error) {
	if u == nil {
		return nil, fmt.Errorf("personalize: no viewer")
	}
	if n <= 0 {
		return []core.PersonalPick{}, nil
	}
	if n > 1000 {
		n = 1000
	}
	if e.opts.UserPolicy != nil {
		u = e.opts.UserPolicy(u)
	}
	if u == nil {
		return nil, core.ErrUnauthorized
	}
	held := e.holdsModel(u.ID)
	if !held {
		// Who only watches this channel doesn't keep a model in memory.
		defer e.dropModel(u.ID)
	}
	if first := core.FirstPicks(ctx); first != nil && !e.hasModel(u.ID) {
		// The viewer's own recommendations take seconds. What they are in the middle of and
		// the rows for everybody are there now.
		if picks, err := e.pick(ctx, u, kinds, min(n, firstPicks), false); err != nil {
			e.log.Debug("personalize: no first picks for a personal channel", "viewer", u.ID, "err", err)
		} else if len(picks) > 0 {
			first(picks)
		}
	}
	return e.pick(ctx, u, kinds, n, true)
}

// firstPicks is enough for the first hours of a personal channel.
const firstPicks = 24

func (e *Engine) hasModel(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.models[id] != nil
}

// pick chooses for Picks. Without wait it takes the recommendations that are there.
func (e *Engine) pick(ctx context.Context, u *core.User, kinds map[string]float64, n int, wait bool) ([]core.PersonalPick, error) {
	excluded, _, err := e.exclusions(ctx, u)
	if err != nil {
		return nil, err
	}
	hc := core.HubContext{Now: e.now()}
	wanted := func(kind string) bool {
		weight := kinds[pickKind(kind)]
		return weight > 0 && !math.IsNaN(weight) && !math.IsInf(weight, 0)
	}
	var rows []core.HomeRow
	if wanted(KindTop10) || wanted(KindContinue) || wanted(KindComfort) || wanted(KindNewReleases) || wanted(KindUpNext) || wanted(KindTraktWatch) {
		preview, err := e.previewHome(context.WithValue(ctx, picksOnlyKey{}, wanted), u, hc, "home", picksPerRow, wait)
		if err != nil {
			return nil, err
		}
		rows = preview.Rows
	}
	if wanted(KindUpNext) {
		b := &builder{e: e, ctx: ctx, user: *u, now: e.now()}
		for _, r := range b.genUpNext() {
			rows = append(rows, legacyRow(r.id, r.title, r.kind, r.reason, r.items))
		}
	}
	if e.opts.PersonalWatchlist != nil && wanted("watchlist") {
		titles, err := e.opts.PersonalWatchlist(ctx, u)
		if err != nil {
			return nil, err
		}
		rows = append(rows, core.HomeRow{Kind: "watchlist", Items: titles, Reason: "From your watchlist"})
	}
	if e.opts.PersonalCollections != nil {
		for kind, weight := range kinds {
			if weight <= 0 || !strings.HasPrefix(kind, "collection:") {
				continue
			}
			key, err := strconv.ParseInt(strings.TrimPrefix(kind, "collection:"), 10, 64)
			if err != nil {
				continue
			}
			titles, err := e.opts.PersonalCollections(ctx, u, core.RatingKey(key))
			if err != nil {
				return nil, err
			}
			rows = append(rows, core.HomeRow{Kind: kind, Items: titles, Reason: "From your collection"})
		}
	}
	var page []core.Title
	for _, row := range rows {
		page = append(page, row.Items...)
	}
	policy := e.policyFor(ctx, u, page)
	type candidate struct {
		title        *core.Title
		kind, reason string
		score        float64
	}
	var candidates []candidate
	for _, row := range rows {
		if row.Hidden || !wanted(row.Kind) {
			continue
		}
		kind := pickKind(row.Kind)
		for i := range row.Items {
			t := &row.Items[i]
			reason := row.ItemReasons[t.Key]
			if reason == "" {
				reason = row.Reason
			}
			candidates = append(candidates, candidate{title: t, kind: kind, reason: reason, score: kinds[kind] / float64(i+1)})
		}
	}
	// Best first, so that a show's episodes are read only for as many as are wanted.
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	var out []core.PersonalPick
	seen := map[core.RatingKey]bool{}
	shows := map[core.RatingKey]bool{}
	var looked, found, failed int
	var unread error
	for _, c := range candidates {
		if len(out) >= n {
			break
		}
		t := *c.title
		if t.Type == core.TypeShow {
			if shows[t.Key] || excluded.contains(&t) || !contentrating.Allowed(t.ContentRating, u.MaxContentRating) || (policy != nil && !policy(&t)) {
				continue
			}
			shows[t.Key] = c.kind != "comfort" // a rewatch is another episode
			episode, err := e.personalEpisode(ctx, u, t.Key, c.kind == "comfort")
			looked++
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				// One series that its provider has deleted left a viewer without any plan,
				// and the plan was tried again and again. It is left out, and so is one that
				// can't be read just now. But when that happens to many, the provider or the
				// database doesn't answer, and what is left is no plan for two days.
				e.log.Debug("personalize: series left out of a personal channel", "key", t.Key, "err", err)
				if !errors.Is(err, core.ErrNotFound) {
					if failed, unread = failed+1, err; failed >= 3 && 4*failed > looked && !core.PartialPicks(ctx) {
						return nil, fmt.Errorf("personalize: %d of %d series unavailable: %w", failed, looked, unread)
					}
				}
				continue
			}
			found++
			if episode == nil {
				continue
			}
			t = *episode
		}
		if seen[t.Key] || excluded.contains(&t) || t.Adult || !contentrating.Allowed(t.ContentRating, u.MaxContentRating) || (policy != nil && !policy(&t)) {
			continue
		}
		if t.Runtime > 24*60*60*1000000000 {
			continue
		}
		if t.Type != core.TypeMovie && t.Type != core.TypeEpisode {
			continue
		}
		if !t.Released.IsZero() && t.Released.After(e.now()) {
			continue
		}
		if c.kind == "nextEpisodes" && e.state != nil {
			ws, err := e.state.Get(ctx, u.ID, t.Key)
			if err != nil {
				return nil, err
			}
			if ws.ViewCount > 0 || ws.ViewOffset > 0 {
				continue
			}
		}
		seen[t.Key] = true
		out = append(out, core.PersonalPick{Title: &t, Reason: c.reason, Kind: c.kind, Score: c.score})
	}
	if failed > 0 && found == 0 && !core.PartialPicks(ctx) {
		return nil, fmt.Errorf("personalize: no series available: %w", unread)
	}
	return out, nil
}

// picksPerRow is how many titles of each recommendation row a personal channel chooses
// from. Home judges all candidates of every row, which is thousands.
const picksPerRow = 40

// picksOnlyKey marks a Home assembled only for Picks. Its value tells which kinds of
// row are wanted.
type picksOnlyKey struct{}

func picksOnly(ctx context.Context) (wanted func(string) bool, ok bool) {
	wanted, ok = ctx.Value(picksOnlyKey{}).(func(string) bool)
	return wanted, ok
}

// forPicks is the part of a model that a personal channel chooses from.
func (m *userModel) forPicks(wanted func(string) bool) *userModel {
	small := *m
	small.rows = nil
	for _, row := range m.rows {
		if !wanted(row.kind) {
			continue
		}
		r := *row
		r.items, r.relaxed = r.items[:min(len(r.items), picksPerRow)], r.relaxed[:min(len(r.relaxed), picksPerRow)]
		r.typed, r.relaxedTyped = nil, nil
		small.rows = append(small.rows, &r)
	}
	return &small
}

// pickKind is the ingredient of a personal channel that a row feeds.
func pickKind(kind string) string {
	switch kind {
	case KindContinue:
		return "continue"
	case KindUpNext:
		return "nextEpisodes"
	case KindComfort:
		return "comfort"
	case KindNewReleases, KindNewThisWeek:
		return "newReleases"
	case "watchlist", KindTraktWatch:
		return "watchlist"
	}
	if strings.HasPrefix(kind, KindCollectionPrefix) {
		return kind
	}
	return "picked"
}

func (e *Engine) holdsModel(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.models[id] != nil || e.flights[id] != nil
}

// dropModel forgets a stored model that was read for Picks alone. A page that wants it
// meanwhile reads it again.
func (e *Engine) dropModel(id int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if m := e.models[id]; id > 0 && m != nil && e.opts.DB != nil && e.flights[id] == nil && !m.publishedInputAt.IsZero() {
		delete(e.models, id)
		delete(e.modelUsed, id)
	}
}

// personalEpisode uses mirrored children only and admits one playable episode
// per show. Next-episode selection itself stays in the existing generator.
func (e *Engine) personalEpisode(ctx context.Context, u *core.User, key core.RatingKey, rewatch bool) (*core.Title, error) {
	children, err := e.catalog.Children(ctx, key)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(children, func(i, j int) bool {
		if children[i].Season != children[j].Season {
			return children[i].Season < children[j].Season
		}
		return children[i].Episode < children[j].Episode
	})
	for _, t := range children {
		if t.Type == core.TypeSeason {
			episode, err := e.personalEpisode(ctx, u, t.Key, rewatch)
			if err != nil {
				return nil, err
			}
			if episode != nil {
				return episode, nil
			}
			continue
		}
		if t.Type != core.TypeEpisode || t.Released.IsZero() || t.Released.After(e.now()) {
			continue
		}
		if e.state != nil && !rewatch {
			ws, err := e.state.Get(ctx, u.ID, t.Key)
			if err != nil {
				return nil, err
			}
			if ws.ViewCount > 0 {
				continue
			}
		}
		return &t, nil
	}
	return nil, nil
}

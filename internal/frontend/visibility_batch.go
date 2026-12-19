package frontend

import (
	"context"
	"reflect"

	"github.com/braedonsaunders/ether/internal/core"
)

// VisibilityEvidencePreparer is a policy that can read visibility evidence
// for a batch of titles once, before they are checked one by one.
type VisibilityEvidencePreparer interface {
	PrepareVisibilityEvidence(context.Context, *core.User, []core.Title) context.Context
}

func (v Visibility) prepareTitles(ctx context.Context, viewer *core.User, titles []core.Title) context.Context {
	if v.PrepareTitleScope != nil {
		ctx = v.PrepareTitleScope(ctx, viewer, titles)
	}
	if v.PrepareTitleChecks != nil {
		ctx = v.PrepareTitleChecks(ctx, viewer, titles)
	}
	if policy, ok := v.Policy.(VisibilityEvidencePreparer); ok {
		ctx = policy.PrepareVisibilityEvidence(ctx, viewer, titles)
	}
	return ctx
}

// VisibleTitles applies the same access rules as Visible, with discovery
// availability read once per distinct library scope in the candidate batch.
func (v Visibility) VisibleTitles(ctx context.Context, viewer *core.User, titles []core.Title) []core.Title {
	ctx = v.prepareTitles(core.WithCatalogViewer(ctx, viewer), viewer, titles)
	type group struct {
		ctx    context.Context
		scope  core.Filter
		scoped bool
		titles []core.Title
		keys   map[core.RatingKey]int
		rows   []int
	}
	var groups []group
	visible := make([]bool, len(titles))
	rowContexts := make([]context.Context, len(titles))
	for i := range titles {
		title := &titles[i]
		rowCtx, ok := v.titleScope(ctx, viewer, title)
		if !ok || !TitleAllowedContext(rowCtx, v.Policy, viewer, title) {
			continue
		}
		scope, scoped := core.LibraryVisibilityScope(rowCtx)
		j := 0
		for ; j < len(groups); j++ {
			g := &groups[j]
			if g.scoped != scoped || scoped && !reflect.DeepEqual(g.scope, scope) {
				continue
			}
			// Availability results are keyed by title identity. Keep distinct
			// projections of that identity in separate batches, and reuse an
			// exact match without passing a duplicate to the availability source.
			if at, exists := g.keys[title.Key]; !exists || reflect.DeepEqual(g.titles[at], *title) {
				break
			}
		}
		if j == len(groups) {
			groups = append(groups, group{ctx: rowCtx, scope: scope, scoped: scoped, keys: make(map[core.RatingKey]int)})
		}
		g := &groups[j]
		if _, exists := g.keys[title.Key]; !exists {
			g.keys[title.Key] = len(g.titles)
			g.titles = append(g.titles, *title)
		}
		g.rows = append(g.rows, i)
		rowContexts[i] = rowCtx
	}
	for _, g := range groups {
		allowed := make(map[core.RatingKey]bool, len(g.titles))
		for _, title := range v.Available(g.ctx, viewer, g.titles) {
			allowed[title.Key] = true
		}
		for _, i := range g.rows {
			title := &titles[i]
			if allowed[title.Key] {
				visible[i], _ = v.parentAllowed(rowContexts[i], viewer, title)
			}
		}
	}
	out := make([]core.Title, 0, len(titles))
	for i, title := range titles {
		if visible[i] {
			out = append(out, title)
		}
	}
	return out
}

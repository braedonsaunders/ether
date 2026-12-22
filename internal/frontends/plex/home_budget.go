package plex

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// withPageReadValues retains earlier read facts while using the deadline of
// the phase that will consume them.
func withPageReadValues(work, source context.Context) context.Context {
	return pageReadContext{Context: work, values: context.WithoutCancel(source)}
}

type pageReadContext struct {
	context.Context
	values context.Context
}

func (c pageReadContext) Value(key any) any { return c.values.Value(key) }

// Prime candidate facts before individual shelves select membership.
func (s *Server) preloadHomeRowFacts(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if loader, ok := s.catalog().(frontend.RowFactsLoader); ok && len(candidates) > 0 {
		loader.LoadRowFacts(ctx, candidates)
	}
	if len(candidates) == 0 {
		return ctx
	}
	return s.prepareHomeVisibility(ctx, pr, candidates)
}

func (s *Server) prepareHomeVisibility(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if policy, ok := s.policy().(frontend.VisibilityEvidencePreparer); ok && len(candidates) > 0 {
		ctx = policy.PrepareVisibilityEvidence(ctx, pr.User, candidates)
	}
	// Each shelf checks its cards against Local folders libraries. Read
	// that admission for every shelf's candidates at once.
	return s.visibilityCtx(ctx).PrepareLocalMovies(ctx, pr.User, candidates)
}

func (s *Server) prepareHomeHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) hubRender {
	page := s.prepareHub(ctx, pr, hs, hc, vis)
	if page.paint == nil {
		page.paint = func(context.Context) model.Hub { return model.Hub{} }
	}
	return page
}

// Variant rendering records errors on the request for ordinary metadata
// pages. A failed shelf must leave its siblings' request state usable.
func readPaintedHomeHub(ctx context.Context, pr *Request, paint func(context.Context) model.Hub) model.Hub {
	if !buildingHomeScreen(ctx) {
		return paint(ctx)
	}
	previous := pr.versionErr
	defer func() { pr.versionErr = previous }()
	row := paint(ctx)
	if pr.versionErr != nil {
		responseexpiry.Note(ctx, time.Unix(1, 0))
		return model.Hub{}
	}
	return row
}

func (s *Server) paintHomePages(ctx context.Context, pr *Request, pages []hubRender) []model.Hub {
	return s.paintHomePagesWithReady(ctx, pr, pages, nil, nil)
}

func (s *Server) paintHomePagesWithReady(ctx context.Context, pr *Request, pages []hubRender, ready map[int]model.Hub, checkpoint func([]model.Hub)) []model.Hub {
	if !buildingHomeScreen(ctx) {
		return s.paintHubPages(ctx, pr, pages)
	}
	if len(ready) != 0 {
		original := pages
		pages = append([]hubRender(nil), original...)
		for i := range ready {
			pages[i] = hubRender{}
		}
		defer func() {
			for i := range original {
				if _, painted := ready[i]; !painted {
					original[i] = pages[i]
				}
			}
		}()
	}
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	rows := make([]model.Hub, len(pages))
	slotsByRow := make([]slotMediaPage, len(pages))
	timed := ctx.Value(homeCheckpointKey{}) != nil && checkpoint != nil
	var ordinary, counted []int
	for i := range pages {
		if row, ok := ready[i]; ok {
			rows[i] = row
			continue
		}
		if timed && len(s.homeTallyShows(pages[i].titles, func(frontend.RatingKey) bool { return false })) > 0 {
			counted = append(counted, i)
		} else {
			ordinary = append(ordinary, i)
		}
	}
	paint := func(indices []int) {
		var refs []frontend.VariantRef
		for _, i := range indices {
			if ctx.Err() != nil {
				break
			}
			rows[i] = readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
				rowBatch := batch
				rowBatch.slots = &slotsByRow[i]
				return pages[i].paint(context.WithValue(ctx, hubTitlePageKey{}, rowBatch))
			})
			if rows[i].HubIdentifier != "" {
				refs = append(refs, slotsByRow[i].refs...)
			}
		}
		if len(refs) == 0 {
			return
		}
		ids, err := s.variantIDsFor(ctx, refs)
		for _, i := range indices {
			slots := &slotsByRow[i]
			if rows[i].HubIdentifier == "" || len(slots.refs) == 0 {
				continue
			}
			if err != nil {
				responseexpiry.Note(ctx, time.Unix(1, 0))
				rows[i] = model.Hub{}
				continue
			}
			for _, finish := range slots.finish {
				finish(ctx, ids)
			}
		}
	}
	paint(ordinary)
	if len(ordinary) > 0 && len(counted) > 0 && ctx.Err() == nil {
		// Complete movie and other unaffected rows before the shared
		// episode tally. The full response keeps its original row order.
		checkpoint(rows)
	}
	paint(counted)
	return rows
}

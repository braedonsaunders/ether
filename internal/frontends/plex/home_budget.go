package plex

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type homeRowBudgetKey struct{}

type homeRowBudget struct {
	until   time.Time
	partial atomic.Bool
}

func withHomeRowBudget(ctx context.Context) context.Context {
	// Leave time for layout and encoding once the row reads stop.
	until := time.Now().Add(1400 * time.Millisecond)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-300*time.Millisecond).Before(until) {
		until = deadline.Add(-300 * time.Millisecond)
	}
	budget := &homeRowBudget{until: until}
	return frontend.WithHomeWorkPending(context.WithValue(ctx, homeRowBudgetKey{}, budget), func() {
		budget.partial.Store(true)
	})
}

func homeRowsPartial(ctx context.Context) bool {
	budget, _ := ctx.Value(homeRowBudgetKey{}).(*homeRowBudget)
	return budget != nil && budget.partial.Load()
}

// Home uses the same short read budget as optional episode enrichment.
// Successful rows keep their normal projection and paging links.
func readHomeRow[T any](ctx context.Context, read func(context.Context) T) T {
	budget, _ := ctx.Value(homeRowBudgetKey{}).(*homeRowBudget)
	if budget == nil {
		return read(ctx)
	}
	deadline := time.Now().Add(optionalPlexReadBudget)
	if budget.until.Before(deadline) {
		deadline = budget.until
	}
	rowCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if rowCtx.Err() == nil {
		result := read(rowCtx)
		if time.Now().Before(deadline) && rowCtx.Err() == nil {
			return result
		}
	}
	budget.partial.Store(true)
	var empty T
	return empty
}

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
		readHomeRow(ctx, func(ctx context.Context) []frontend.Title {
			return loader.LoadRowFacts(ctx, candidates)
		})
	}
	if len(candidates) == 0 {
		return ctx
	}
	if prepared := readHomeRow(ctx, func(work context.Context) context.Context {
		return s.prepareHomeVisibility(work, pr, candidates)
	}); prepared != nil {
		return withPageReadValues(ctx, prepared)
	}
	return ctx
}

func (s *Server) prepareHomeVisibility(ctx context.Context, pr *Request, candidates []frontend.Title) context.Context {
	if policy, ok := s.policy().(frontend.VisibilityEvidencePreparer); ok && len(candidates) > 0 {
		ctx = policy.PrepareVisibilityEvidence(ctx, pr.User, candidates)
	}
	return ctx
}

func (s *Server) prepareHomeHub(ctx context.Context, pr *Request, hs hubSpec, hc hubCtx, vis frontend.Visibility) hubRender {
	page := readHomeRow(ctx, func(ctx context.Context) hubRender {
		return s.prepareHub(ctx, pr, hs, hc, vis)
	})
	if page.paint == nil {
		page.paint = func(context.Context) model.Hub { return model.Hub{} }
	}
	return page
}

// Variant rendering records errors on the request for ordinary metadata
// pages. A failed shelf must leave its siblings' request state usable.
func readPaintedHomeHub(ctx context.Context, pr *Request, paint func(context.Context) model.Hub) model.Hub {
	budget, _ := ctx.Value(homeRowBudgetKey{}).(*homeRowBudget)
	if budget == nil {
		return paint(ctx)
	}
	previous := pr.versionErr
	defer func() { pr.versionErr = previous }()
	return readHomeRow(ctx, func(ctx context.Context) model.Hub {
		row := paint(ctx)
		if pr.versionErr != nil {
			budget.partial.Store(true)
			return model.Hub{}
		}
		return row
	})
}

func (s *Server) paintHomePages(ctx context.Context, pr *Request, pages []hubRender) []model.Hub {
	budget, _ := ctx.Value(homeRowBudgetKey{}).(*homeRowBudget)
	if budget == nil {
		return s.paintHubPages(ctx, pr, pages)
	}
	// Use the remaining screen budget for shared reads, then retain the
	// short deadline and independent variant error handling for each painter.
	ctx, cancel := context.WithDeadline(ctx, budget.until)
	defer cancel()
	ctx, batch := s.prepareHubPages(ctx, pr, pages)
	rows := make([]model.Hub, len(pages))
	slotsByRow := make([]slotMediaPage, len(pages))
	var refs []frontend.VariantRef
	for i := range pages {
		rows[i] = readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
			batch.slots = &slotsByRow[i]
			return pages[i].paint(context.WithValue(ctx, hubTitlePageKey{}, batch))
		})
		if rows[i].HubIdentifier != "" {
			refs = append(refs, slotsByRow[i].refs...)
		}
	}
	if len(refs) > 0 {
		// Successful shelves share one allocation. If that fails, give each
		// affected shelf its own short attempt and error state.
		ids, err := s.variantIDsFor(ctx, refs)
		for i := range rows {
			slots := &slotsByRow[i]
			if rows[i].HubIdentifier == "" || len(slots.refs) == 0 {
				continue
			}
			if err == nil {
				for _, finish := range slots.finish {
					finish(ctx, ids)
				}
			} else {
				rows[i] = readPaintedHomeHub(ctx, pr, func(ctx context.Context) model.Hub {
					s.finishSlotPage(ctx, pr, slots)
					return rows[i]
				})
			}
		}
	}
	return rows
}

func (s *Server) budgetedHomeLiveRows(ctx context.Context, r *http.Request, count int) []model.Hub {
	return readHomeRow(ctx, func(ctx context.Context) []model.Hub {
		return s.liveHomeRows(r.WithContext(ctx), count)
	})
}

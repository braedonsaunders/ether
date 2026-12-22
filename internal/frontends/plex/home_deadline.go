package plex

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"
)

type coldHomeBuild struct {
	stamp            homeStamp
	cancel           context.CancelFunc
	done             chan struct{}
	superseded       atomic.Bool
	partial          atomic.Pointer[homeEntry]
	partialDelivered atomic.Bool

	page   *homeEntry
	result homeBuild
	rated  sync.Once
	stored bool
	err    error
}

type homeCheckpointKey struct{}

// startColdHomeLocked shares construction across requests with the same
// visibility stamp. The caller holds the Home cache lock.
func (s *Server) startColdHomeLocked(r *http.Request, build homeBuildFunc, key, route string, rev frontend.HomeRevision, hard homeStamp, soft string, smallHost bool) *coldHomeBuild {
	c := s.homeCache()
	if c.closing || r.Context().Err() != nil {
		return nil
	}
	if prior := c.cold[key]; prior != nil {
		if prior.stamp == hard {
			return prior
		}
		prior.superseded.Store(true)
		prior.cancel()
	} else if len(c.cold) >= homeRefreshQueue {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
	flight := &coldHomeBuild{stamp: hard, cancel: cancel, done: make(chan struct{})}
	if c.cold == nil {
		c.cold = make(map[string]*coldHomeBuild)
	}
	c.cold[key] = flight
	c.generation++
	generation := c.generation
	tmpl, pr := detachedTemplate(r, FromContext(r.Context()))
	backgroundDone := perftrace.BeginBackgroundWork(ctx)
	c.activity.Add()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer c.activity.Done()
		defer backgroundDone()
		defer cancel()
		defer func() {
			c.mu.Lock()
			if c.cold[key] == flight {
				delete(c.cold, key)
			}
			close(flight.done)
			c.mu.Unlock()
		}()
		defer func() {
			if value := recover(); value != nil {
				s.log.Error("Plex Home build panicked", "path", tmpl.URL.Path, "panic", value)
				flight.err = errors.New("Plex Home build failed")
			}
		}()
		perftrace.CataloguePhase(ctx, "home_build_admission")
		work, finish, ok := frontend.StartHomeBuild(ctx, func(stage string) {
			s.log.Warn("Plex Home build timed out", "stage", stage)
		})
		if !ok {
			return
		}
		defer finish()
		work = withRequest(reqmemo.With(work), &pr)
		work = context.WithValue(work, homeCheckpointKey{}, flight)
		flight.page, flight.result, flight.stored, flight.err = s.buildHomeEntry(tmpl.WithContext(work), build,
			key, route, rev, hard, soft, smallHost, generation)
	}()
	return flight
}

func (s *Server) waitColdHome(w http.ResponseWriter, r *http.Request, flight *coldHomeBuild) {
	if flight != nil {
		ctx := r.Context()
		if flight.partialDelivered.Load() {
			select {
			case <-flight.done:
			default:
				if s.writeColdHomePartial(w, r, flight) {
					return
				}
			}
		}
		cutoff, stop := frontend.HomeResponseCutoff(ctx)
		defer stop()
		select {
		case <-flight.done:
		case <-cutoff:
		case <-ctx.Done():
			return
		}
		if flight.superseded.Load() {
			writePluginShelfError(w, frontend.ErrNotAvailable)
			return
		}
		select {
		case <-flight.done:
			if flight.err == nil && flight.page != nil {
				if s.deliverBuiltHome(w, r, flight.page, flight.result, false) && flight.stored && ctx.Err() == nil {
					flight.rated.Do(flight.result.submitPosterRatings)
				}
				return
			}
		default:
		}
		if s.writeColdHomePartial(w, r, flight) {
			return
		}
		select {
		case <-flight.done:
			if flight.err != nil {
				writeBuiltHomeError(w, flight.result, flight.err)
				return
			}
		default:
		}
	}
	writePluginShelfError(w, frontend.ErrNotAvailable)
}

func (s *Server) writeColdHomePartial(w http.ResponseWriter, r *http.Request, flight *coldHomeBuild) bool {
	ctx := r.Context()
	page := flight.partial.Load()
	if ctx.Err() != nil || page == nil || !responseexpiry.Valid(page.until, s.now()) ||
		!page.checks.Valid(ctx) || flight.superseded.Load() {
		return false
	}
	writeHomePartialHeaders(w)
	if s.writeBody(w, r, http.StatusOK, page.body, nil, page.offset, page.total) {
		flight.partialDelivered.Store(true)
	}
	return true
}

// An independent row can be made ready before slower catalogue work when the
// screen has no useful checkpoint yet.
func needsHomeCheckpoint(ctx context.Context) bool {
	flight, _ := ctx.Value(homeCheckpointKey{}).(*coldHomeBuild)
	return flight != nil && flight.partial.Load() == nil
}

// checkpointHome makes only rendered, authorized rows available to the
// transport. The final page is published through the ordinary Home cache.
func (s *Server) checkpointHome(r *http.Request, mc *model.MediaContainer) {
	ctx := r.Context()
	flight, _ := ctx.Value(homeCheckpointKey{}).(*coldHomeBuild)
	if flight == nil || ctx.Err() != nil || len(mc.Hub) == 0 {
		return
	}
	body, err := s.encodeResponse(r, mc)
	if err != nil {
		return
	}
	s.saveHomeCheckpoint(ctx, mc, body)
}

func (s *Server) saveHomeCheckpoint(ctx context.Context, mc *model.MediaContainer, body []byte) {
	flight, _ := ctx.Value(homeCheckpointKey{}).(*coldHomeBuild)
	if flight == nil || ctx.Err() != nil || len(mc.Hub) == 0 {
		return
	}
	expiry := responseexpiry.From(ctx)
	if !responseexpiry.Valid(expiry.Until(), s.now()) {
		return
	}
	flight.partial.Store(&homeEntry{
		body: body, offset: mc.Offset, total: mc.TotalSize, until: expiry.Until(), checks: expiry.DeliveryChecks(),
	})
}

// prepareHomeContinue paints the progress row ahead of the slower Home
// sources. The caller reuses that same page in the final layout.
func (s *Server) prepareHomeContinue(ctx context.Context, pr *Request, progress []hubSpec) ([]hubRender, []model.Hub) {
	if _, timed := ctx.Value(homeCheckpointKey{}).(*coldHomeBuild); !timed || len(progress) == 0 {
		return nil, nil
	}
	ctx = s.preloadHomeRowFacts(ctx, pr, progress[0].Items)
	pages := []hubRender{s.prepareHomeHub(ctx, pr, progress[0], hubCtx{}, s.visibilityCtx(ctx))}
	return pages, s.paintHomePages(ctx, pr, pages)
}

func (s *Server) checkpointHomeRows(r *http.Request, rows []model.Hub, hc frontend.HubContext, count int, composed, promoted, moved bool, selection homeHubSelection, inScope func(model.Hub) bool) {
	ctx := r.Context()
	if _, timed := ctx.Value(homeCheckpointKey{}).(*coldHomeBuild); !timed || len(rows) == 0 {
		return
	}
	pr := FromContext(ctx)
	hubs := make([]frontend.Hub, len(rows))
	neutral := make([]frontend.NeutralHomeRow, len(rows))
	for i, row := range rows {
		hubs[i], neutral[i] = homeLayoutFacts(row)
	}
	rows = s.arrangeHomeRows(ctx, pr, hc, "home", rows, hubs, neutral)
	mc := hubContainer()
	mc.Hub = stableHomeHubs(pr, rows)
	if composed {
		for i := range mc.Hub {
			mc.Hub[i] = scopedHomeStyle(mc.Hub[i])
			if promoted {
				mc.Hub[i].Promoted = model.Ptr(true)
			}
			if moved && mc.Hub[i].HubIdentifier == "home.continue" {
				mc.Hub[i] = projectMovedContinue(mc.Hub[i])
			}
		}
	}
	finalizeHomeHubs(pr, mc, count, func(row model.Hub) bool {
		if inScope != nil && !inScope(row) {
			return false
		}
		if row.HubIdentifier == movedContinueHubID {
			return selection.keep(row.HubIdentifier, "home.continue")
		}
		return selection.keep(row.HubIdentifier)
	})
	s.checkpointHome(r, mc)
}

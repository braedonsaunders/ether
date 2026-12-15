package service

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// BatchVisibility lets the workers warm the source's discovery evidence cache
// for queued titles together. The source must use a memoizing availability filter.
// Configure before serving.
func (q *MetadataQueue) BatchVisibility(source Source) {
	q.mu.Lock()
	q.visibility = &source
	q.mu.Unlock()
}

func (q *MetadataQueue) prepareJobs(ready chan<- artworkMetadataJob) {
	defer q.workers.Done()
	for {
		select {
		case <-q.ctx.Done():
			return
		case first := <-q.jobs:
			q.mu.Lock()
			source := q.visibility
			q.mu.Unlock()

			jobs := []artworkMetadataJob{first}
			// An isolated job cannot warm multiple title keys. Dispatch it immediately.
			if source != nil && len(q.jobs) > 0 {
				jobs = q.collectVisibilityBatch(jobs)
				if q.ctx.Err() != nil {
					return
				}
				ctx, cancel := context.WithTimeout(q.ctx, 2*time.Second)
				source.warmMetadataVisibility(ctx, q.active, jobs)
				cancel()
			}
			for _, job := range jobs {
				select {
				case <-q.ctx.Done():
					return
				case ready <- job:
				}
			}
		}
	}
}

func (q *MetadataQueue) collectVisibilityBatch(jobs []artworkMetadataJob) []artworkMetadataJob {
	// A page can submit jobs in quick succession. Give it a short window to
	// join this batch, without delaying a full queue.
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	for len(jobs) < cap(q.jobs) {
		select {
		case job := <-q.jobs:
			jobs = append(jobs, job)
		case <-timer.C:
			return jobs
		case <-q.ctx.Done():
			return jobs
		}
	}
	return jobs
}

func (a Source) warmMetadataVisibility(ctx context.Context, active func(context.Context, int64) (*core.User, error), jobs []artworkMetadataJob) {
	vis := a.Visibility
	// The standard artwork source uses section checks. Custom title scopes
	// can put different evidence filters in the context for individual titles.
	if a.Catalog == nil || active == nil || vis.FilterAvailable == nil || vis.TitleScope != nil {
		return
	}
	keysByViewer := make(map[int64]map[core.RatingKey]struct{})
	for _, job := range jobs {
		req := job.request
		if req.Viewer == nil || req.Channel != "" || isNonCatalogArtworkKey(req.Item) {
			continue
		}
		switch req.Item.Kind() {
		case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode, core.KindLocal:
			keys := keysByViewer[req.Viewer.ID]
			if keys == nil {
				keys = make(map[core.RatingKey]struct{})
				keysByViewer[req.Viewer.ID] = keys
			}
			keys[req.Item] = struct{}{}
		}
	}
	for id, keys := range keysByViewer {
		if len(keys) < 2 || ctx.Err() != nil {
			continue
		}
		viewer, err := active(ctx, id)
		if err != nil || viewer == nil || viewer.ID != id {
			continue
		}
		if policy, ok := vis.Policy.(core.UserPolicySource); ok {
			viewer = policy.UserPolicy(viewer)
			if viewer == nil || viewer.ID != id {
				continue
			}
		}
		viewerCtx := core.WithCatalogViewer(ctx, viewer)
		titles := make([]core.Title, 0, len(keys))
		for key := range keys {
			title, err := a.title(ctx, key)
			if err == nil && title != nil && title.Key == key && title.IsReleased(a.now()) && vis.TitleAllowedContext(viewerCtx, viewer, title) {
				titles = append(titles, *title)
			}
		}
		if len(titles) > 1 {
			// The verdicts are intentionally discarded. Read still checks the
			// active viewer, title and parent policy, and current sessions. Its
			// evidence lookup can reuse the availability cache only while the
			// title facts and availability policy match and the entry is fresh.
			vis.Available(viewerCtx, viewer, titles)
		}
	}
}

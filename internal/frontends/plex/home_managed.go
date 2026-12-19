package plex

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontend/kit/responseexpiry"
)

type homeProgressKey struct{}
type homePluginLoadingKey struct{}

var homeFallbackWorkers = make(chan struct{}, 3)

func publishHomeRows(ctx context.Context, b homeBuild) {
	if publish, ok := ctx.Value(homeProgressKey{}).(func(homeBuild)); ok {
		publish(b)
	}
}

func (s *Server) serveManagedHome(w http.ResponseWriter, r *http.Request, route, key string, hard homeStamp, soft string, rev frontend.HomeRevision, build homeBuildFunc, live bool) {
	ctx := r.Context()
	pr := FromContext(ctx)
	c := s.homeCache()
	cutoff, stop := frontend.HomeResponseCutoff(ctx)
	defer stop()
	var started, observed *homeFlight
	expired := false
	joined := false
	for {
		now := time.Now()
		c.mu.Lock()
		e := c.entries[key]
		match := e != nil && e.hard.matches(hard, e.pluginItems)
		if e != nil && e.flight != nil && e.flight.updated != nil && !e.flight.hard.matches(hard, true) {
			e.flight.cancel()
		}
		valid := match && !e.pending && responseexpiry.Valid(e.until, s.now())
		if valid && len(e.checks) != 0 {
			c.mu.Unlock()
			valid = e.checks.Valid(ctx)
			c.mu.Lock()
			if c.entries[key] != e {
				c.mu.Unlock()
				continue
			}
			valid = valid && responseexpiry.Valid(e.until, s.now())
		}
		if live && started == nil && observed == nil && (e == nil || e.flight == nil) {
			valid = false
		}
		stale := !valid || e.soft != soft || hard.volatileKindSync && e.pluginItems && e.hard.kindSync != hard.kindSync || now.Sub(e.builtAt) >= homeRefreshAfter ||
			e.outcome == homeProvisional && now.Sub(e.builtAt) >= homeProvisionalRefresh
		head := r.Method == http.MethodHead
		if !c.closing && !head && started == nil && stale && (e == nil || e.flight == nil) &&
			(!match || now.Sub(e.failedAt) >= homeProvisionalRefresh) {
			if !valid {
				var progress *homeEntry
				if match {
					progress = e.progress
				}
				if e == nil && len(c.entries) >= homeCacheMaxEntries {
					var victim *homeEntry
					for _, candidate := range c.entries {
						if candidate.flight == nil && (victim == nil || candidate.usedAt.Before(victim.usedAt)) {
							victim = candidate
						}
					}
					if victim == nil {
						c.mu.Unlock()
						s.writeManagedHomePartial(w, r, nil)
						return
					}
					c.bytes -= victim.size
					c.dropProgress(victim)
					delete(c.entries, victim.key)
				}
				if e != nil {
					c.bytes -= e.size
					if progress == nil {
						c.dropProgress(e)
					}
				}
				e = &homeEntry{key: key, route: route, hard: hard, soft: soft, pending: true, usedAt: now, progress: progress}
				c.entries[key] = e
			}
			c.generation++
			parent, cancel := context.WithCancel(s.ctx)
			started = &homeFlight{hard: hard, cancel: cancel, updated: make(chan struct{})}
			if e.progress != nil && e.progress.soft == soft && e.progress.hard == hard {
				started.baseline = e.progress
			}
			e.flight, e.queued = started, false
			needFallback := !valid && e.progress == nil
			tmpl, prc := detachedTemplate(r, pr)
			input := homeEntry{key: key, route: route, hard: hard, soft: soft, generation: c.generation,
				scope: frontend.SectionHubScopeFrom(ctx), smallHost: frontend.SmallHostHomeRead(ctx),
				build: build, tmpl: tmpl, pr: prc, flight: started}
			e.tmpl, e.pr, e.build, e.scope = tmpl, prc, build, input.scope
			c.work.Add(1)
			c.activity.Add()
			go func() {
				defer c.work.Done()
				defer c.activity.Done()
				s.buildManagedHome(parent, input, rev)
			}()
			if needFallback {
				c.work.Add(1)
				c.activity.Add()
				go func() {
					defer c.work.Done()
					defer c.activity.Done()
					s.buildManagedFallback(ctx, input, rev)
				}()
			}
			c.mu.Unlock()
			continue
		}
		if valid {
			e.usedAt = now
			c.mu.Unlock()
			s.writeManagedHome(w, r, e)
			return
		}
		if head {
			c.mu.Unlock()
			s.writeHomeHead(w, r)
			return
		}
		var progress *homeEntry
		var updated <-chan struct{}
		var pluginLoading bool
		if e != nil {
			e.usedAt = now
			if e.flight != nil {
				observed, updated = e.flight, e.flight.updated
				pluginLoading = observed.pluginLoading
				joined = joined || started == nil && observed.hard.matches(hard, true)
			}
			if match && e.progress != nil && e.progress.hard.matches(hard, e.progress.pluginItems) {
				progress = e.progress
			}
		}
		var buildErr error
		if started != nil {
			buildErr = started.err
		} else if observed != nil && observed.hard.matches(hard, true) {
			buildErr = observed.err
		}
		c.mu.Unlock()
		if progress != nil && responseexpiry.Valid(progress.until, s.now()) && progress.checks.Valid(ctx) {
			publishHomePartial(r, progress.body)
			if joined || expired || updated == nil || progress.snapshot != nil && progress.snapshot.pluginPartial {
				s.writeManagedHomePartial(w, r, progress)
				return
			}
		}
		if buildErr != nil && updated == nil {
			writePluginShelfError(w, buildErr)
			return
		}
		if updated == nil || expired && pluginLoading {
			s.writeManagedHomePartial(w, r, nil)
			return
		}
		select {
		case <-updated:
		case <-cutoff:
			expired = true
			cutoff = nil
		case <-ctx.Done():
			return
		}
	}
}

func (s *Server) writeManagedHome(w http.ResponseWriter, r *http.Request, page *homeEntry) {
	publishHomePartial(r, page.body)
	s.writeBody(w, r, http.StatusOK, page.body, page.gz, page.offset, page.total)
	if r.Method == http.MethodGet && r.Context().Err() == nil {
		pr := FromContext(r.Context())
		s.recordCompactImpressions(pr, s.hubContext(pr, page.section), page.impressions)
		s.warmKey(r.Context(), pr, page.warm)
	}
}

func (s *Server) writeManagedHomePartial(w http.ResponseWriter, r *http.Request, page *homeEntry) {
	w.Header().Set("Cache-Control", "no-store")
	if page == nil {
		WritePartialHome(w, r, nil)
		return
	}
	pr := FromContext(r.Context())
	publishHomePartial(r, page.body)
	writePartialHomeFormat(w, r, page.body, pr.Format)
	if r.Context().Err() == nil {
		s.recordCompactImpressions(pr, s.hubContext(pr, page.section), page.impressions)
	}
}

func (s *Server) buildManagedFallback(request context.Context, input homeEntry, rev frontend.HomeRevision) {
	// Like the full publisher, the fallback owns its read snapshot and
	// request copy. Its lifetime ends when the waiting request goes away.
	defer func() {
		if err := recover(); err != nil {
			s.log.Error("Home fallback failed", "route", input.route, "error", err)
		}
	}()
	// Give the full publisher one row's budget to publish the first
	// snapshot. Start a second build only while no published rows exist.
	timer := time.NewTimer(optionalPlexReadBudget)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-request.Done():
		return
	case <-s.ctx.Done():
		return
	}
	c := s.homeCache()
	c.mu.Lock()
	e := c.entries[input.key]
	needed := e != nil && e.flight == input.flight && e.pending && e.progress == nil
	c.mu.Unlock()
	if !needed {
		return
	}
	select {
	case homeFallbackWorkers <- struct{}{}:
		defer func() { <-homeFallbackWorkers }()
	default:
		return
	}
	pr := input.pr
	parent, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stop := context.AfterFunc(request, cancel)
	defer stop()
	if deadline, ok := request.Deadline(); ok {
		var stopDeadline context.CancelFunc
		parent, stopDeadline = context.WithDeadline(parent, deadline)
		defer stopDeadline()
	}
	ctx := reqmemo.With(frontend.WithSectionHubScope(withRequest(parent, &pr), input.scope))
	if input.smallHost {
		ctx = frontend.WithSmallHostHomeRead(ctx)
	}
	if s.plexMetaOn() {
		ctx = frontend.WithPlexSaferRating(ctx)
	}
	ctx = withHomeBuildRevision(withHomeRowBudget(ctx), &pr, rev)
	ctx, expiry, _ := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	r := input.tmpl.WithContext(ctx)
	b := s.buildHomeScreen(r, input.build)
	input.until, input.checks = expiry.Until(), expiry.Checks()
	s.saveManagedProgress(r, input, b, true)
}

func (s *Server) saveManagedProgress(r *http.Request, input homeEntry, b homeBuild, fallback bool) {
	ctx := r.Context()
	if b.mc == nil || len(b.mc.Hub) == 0 || ctx.Err() != nil {
		return
	}
	flight := input.flight
	c := s.homeCache()
	c.mu.Lock()
	baseline := flight.baseline
	c.mu.Unlock()
	if !fallback && baseline != nil && baseline.snapshot != nil && baseline.section == b.section &&
		responseexpiry.Valid(baseline.until, s.now()) && baseline.checks.Valid(ctx) {
		b = mergeHomeProgress(FromContext(ctx), b, *baseline.snapshot)
		if input.until.IsZero() || !baseline.until.IsZero() && baseline.until.Before(input.until) {
			input.until = baseline.until
		}
		input.checks = append(input.checks, baseline.checks...)
	}
	body, err := s.encodeResponse(r, b.mc)
	if err != nil || len(body) > homeCacheMaxBytes/8 {
		return
	}
	input.body, input.section, input.snapshot = body, b.section, &b
	input.size = int64(2*len(body) + 2048)
	input.impressions = s.impressionHubs(FromContext(ctx), b.mc.Hub, b.served)
	// Until plugin participation is known, require the plugin stamp too.
	input.pluginItems, input.flight = true, nil
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.entries[input.key]
	if current == nil || current.flight != flight || ctx.Err() != nil ||
		current.generation == input.generation && !current.pending {
		return
	}
	if fallback {
		flight.baseline = &input
		if current.progress != nil {
			return
		}
	}
	replaced := int64(0)
	if current.progress != nil {
		replaced = current.progress.size
	}
	for c.progressBytes-replaced+input.size > homeProgressMaxBytes {
		var victim *homeEntry
		for _, e := range c.entries {
			if e != current && e.flight == nil && e.progress != nil && (victim == nil || e.usedAt.Before(victim.usedAt)) {
				victim = e
			}
		}
		if victim == nil {
			return
		}
		c.dropProgress(victim)
	}
	c.progressBytes += input.size - replaced
	current.progress = &input
	notifyHomeFlight(flight)
}

// dropProgress runs under the home cache lock.
func (c *homeCache) dropProgress(e *homeEntry) {
	if e.progress != nil {
		c.progressBytes -= e.progress.size
		e.progress = nil
	}
}

func mergeHomeProgress(pr *Request, current, baseline homeBuild) homeBuild {
	// Both inputs went through the route's filters and layout. A paged response
	// is already a window of the row set, so retain its own offsets and rows.
	if pr.HasPage {
		return current
	}
	mc := *current.mc
	mc.Hub = slices.Clone(mc.Hub)
	current.served = maps.Clone(current.served)
	if current.served == nil {
		current.served = make(map[string]frontend.Hub)
	}
	seen := make(map[string]bool, len(mc.Hub))
	for _, row := range mc.Hub {
		seen[row.HubIdentifier] = true
	}
	for _, row := range baseline.mc.Hub {
		id := row.HubIdentifier
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		mc.Hub = append(mc.Hub, row)
		if source, ok := baseline.served[id]; ok {
			current.served[id] = source
		}
	}
	mc.Size = len(mc.Hub)
	current.mc = &mc
	return current
}

func notifyHomeFlight(f *homeFlight) {
	close(f.updated)
	f.updated = make(chan struct{})
}

func (s *Server) buildManagedHome(parent context.Context, input homeEntry, rev frontend.HomeRevision) {
	c := s.homeCache()
	f := input.flight
	defer func() {
		failed := parent.Err() == nil
		if err := recover(); err != nil {
			s.log.Error("Home build failed", "route", input.route, "error", err)
		}
		f.cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		if e := c.entries[input.key]; e != nil && e.flight == f {
			e.flight = nil
			if failed && e.generation != input.generation {
				e.failedAt = time.Now()
			}
		}
		close(f.updated)
	}()
	ctx, finish, admitted := frontend.StartHomeBuild(parent, func(row string) {
		s.log.Warn("Home took too long to build", "route", input.route, "row", row, "problem", "home-build-timeout")
	})
	if !admitted {
		return
	}
	defer finish()
	pr := input.pr
	ctx = reqmemo.With(frontend.WithSectionHubScope(withRequest(ctx, &pr), input.scope))
	if s.plexMetaOn() {
		ctx = frontend.WithPlexSaferRating(ctx)
	}
	ctx = withHomeBuildRevision(withFullHomeRowBudget(ctx), &pr, rev)
	ctx = context.WithValue(ctx, homePluginLoadingKey{}, func(loading bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if current := c.entries[input.key]; current != nil && current.flight == f {
			f.pluginLoading = loading
			if loading {
				notifyHomeFlight(f)
			}
		}
	})
	ctx, expiry, cacheable := s.getHost().TrackBrowseExpiry(withSectionHubGateRevision(ctx, rev))
	ctx = context.WithValue(ctx, homeProgressKey{}, func(b homeBuild) {
		snapshot := input
		snapshot.until, snapshot.checks = expiry.Until(), expiry.Checks()
		s.saveManagedProgress(input.tmpl.WithContext(ctx), snapshot, b, false)
	})
	r := input.tmpl.WithContext(ctx)
	b := s.buildHomeScreen(r, input.build)
	input.until, input.checks = expiry.Until(), expiry.Checks()
	if b.err != nil {
		c.mu.Lock()
		f.err = b.err
		c.mu.Unlock()
		return
	}
	if b.skipCache || b.outcome == homeFailed || (isSectionHome(input.route) && b.outcome == homeProvisional) || pr.versionErr != nil || !cacheable || ctx.Err() != nil {
		s.saveManagedProgress(r, input, b, false)
		return
	}
	entry, err := s.prepareHomeEntry(r, b, input)
	if err != nil {
		s.log.Error("encode response", "path", r.URL.Path, "err", err)
		return
	}
	s.collectHomeEntryFacts(r, b, entry)
	s.storeHome(ctx, entry)
	c.mu.Lock()
	stored := c.entries[input.key] == entry
	c.mu.Unlock()
	if !stored {
		s.saveManagedProgress(r, input, b, false)
	}
}

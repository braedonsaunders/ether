package livetv

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

func providerInputKey(raw string, headers http.Header, rawHeaders map[string]string) string {
	return tapKey(raw+"\x00"+tapKey("", redirectMediaHeaders(rawHeaders)), headers)
}

func (r *tapRegistry) unmanagedInUseLocked(source string) int {
	n := 0
	for t := range r.bySource[source] {
		if !t.managed {
			n++
		}
	}
	return n
}

func (r *tapRegistry) inUseLocked(source string) int {
	return len(r.inputs[source]) + r.unmanagedInUseLocked(source) + r.external[source] + len(r.kept[source])
}

func (r *tapRegistry) inUse(source string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inUseLocked(source)
}

// holdProviderInput accounts for one logical upstream, including the gaps
// between HLS requests. Probes, relays and passthrough of the same input
// share it. Finite archive inputs use a distinct key for every range.
func (s *Service) holdProviderInput(source, key string, limit int) (func(), error) {
	return s.acquireProviderInput(context.Background(), source, key, limit)
}

// providerInputRef names an input that holds a place of a provider account.
type providerInputRef struct{ source, key string }

func (s *Service) acquireProviderInput(ctx context.Context, source, key string, limit int) (func(), error) {
	if source == "" {
		return nil, nil
	}
	r := &s.inputRelay.taps
	if ctx.Value(spareKey{}) == nil {
		if limit <= 0 || recorderOf(ctx) != nil {
			r.endBorrowed(ctx, source)
		}
		release, err := s.takeProviderInput(ctx, source, key, limit)
		for errors.Is(err, ErrProviderBusy) && r.endSpares(ctx, source) {
			release, err = s.takeProviderInput(ctx, source, key, limit)
		}
		return release, err
	}
	// A backup is opened while its channel's own input is silent, and may have the last
	// place: whoever presses gets it back (endSpares). It takes none while somebody waits.
	if r.wanted(source) {
		return nil, ErrProviderBusy
	}
	return s.takeProviderInput(ctx, source, key, limit)
}

func (s *Service) takeProviderInput(ctx context.Context, source, key string, limit int) (func(), error) {
	r := &s.inputRelay.taps
	r.mu.Lock()
	keys := r.inputs[source]
	inUse, mine := r.inUseLocked(source), false
	if rec := recorderOf(ctx); rec != nil && r.kept[source][rec.job.ID] {
		inUse, mine = inUse-1, true
	}
	if keys[key] == 0 && (limit > 0 && inUse >= limit || ctx.Value(dvrTuneKey{}) != nil && !mine && r.waitingViewers[source] > 0) {
		r.mu.Unlock()
		return nil, ErrProviderBusy
	}
	if keys == nil {
		keys = map[string]int{}
		if r.inputs == nil {
			r.inputs = map[string]map[string]int{}
		}
		r.inputs[source] = keys
	}
	keys[key]++
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			keys[key]--
			if keys[key] == 0 {
				delete(keys, key)
				if ref := (providerInputRef{source, key}); r.delivered[ref] {
					delete(r.delivered, ref)
					r.streamEndedLocked(source, time.Now())
				}
			}
			if len(keys) == 0 {
				delete(r.inputs, source)
			}
			r.mu.Unlock()
		})
	}, nil
}

// A viewer gets preference only while actively retrying admission to this
// account. Recorders sharing an already-open input can still join it.
func (r *tapRegistry) preferViewer(source string) func() {
	r.mu.Lock()
	if r.waitingViewers == nil {
		r.waitingViewers = make(map[string]int)
	}
	r.waitingViewers[source]++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		r.waitingViewers[source]--
		if r.waitingViewers[source] == 0 {
			delete(r.waitingViewers, source)
		}
		r.mu.Unlock()
	}
}

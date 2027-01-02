package notify

import (
	"context"
	"github.com/braedonsaunders/ether/internal/newznab"
	"time"
)

// indexerAlert is protected by healthMu. A new outage replaces its pointer,
// so an older in-flight write cannot overwrite a later recovery or outage.
type indexerAlert struct {
	state         string
	pending, sent bool
	retryAt       time.Time
}

// ObserveIndexer alerts once per outage, retrying failed queue writes at most
// once a minute. Database waits never hold the shared health mutex.
func (s *Service) ObserveIndexer(e newznab.Event) {
	if e.Cached || e.Kind == "cache" || e.SpeculativeHeld {
		return
	}
	budget := e.BudgetExhausted || e.RateLimited
	state := ""
	if !e.Success {
		state = "outage"
		switch {
		case budget && !e.PausedUntil.IsZero():
			// Its own state: an allowance used up later is told too.
			state = "paused"
		case budget:
			state = "budget"
		}
	}
	key := e.Indexer + "\x00" + e.Kind
	s.healthMu.Lock()
	if s.indexerAlerts == nil {
		s.indexerAlerts = map[string]*indexerAlert{}
	}
	if state == "" {
		previous := s.indexerAlerts[key]
		delete(s.indexerAlerts, key)
		s.healthMu.Unlock()
		if previous != nil && previous.sent {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := s.Emit(ctx, Event{Kind: "indexer.recovered", Title: e.Indexer, Message: "The indexer is responding again.", At: e.At}); err != nil {
				s.indexerLog.Fail(err)
			}
		}
		return
	}
	a := s.indexerAlerts[key]
	if a == nil || a.state != state {
		a = &indexerAlert{state: state}
		s.indexerAlerts[key] = a
	}
	if a.sent || a.pending || s.opts.Now().Before(a.retryAt) {
		s.healthMu.Unlock()
		return
	}
	a.pending = true
	s.healthMu.Unlock()
	kind := "indexer.outage"
	message := "An indexer operation failed. See server logs for details."
	if budget {
		kind = "indexer.budget"
		message = "The indexer's daily budget has been exhausted."
		if state == "paused" {
			message = "The indexer asked Ether to slow down. Ether asks it again after " + e.PausedUntil.Local().Format("2 Jan 15:04 MST") + "."
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := s.Emit(ctx, Event{Kind: kind, Title: e.Indexer, Message: message, At: e.At})
	s.healthMu.Lock()
	if s.indexerAlerts[key] == a {
		a.pending = false
		if err == nil {
			a.sent = true
		} else {
			a.retryAt = s.opts.Now().Add(time.Minute)
		}
	}
	s.healthMu.Unlock()
	if err != nil {
		s.indexerLog.Fail(err)
	} else {
		s.indexerLog.OK()
	}
}

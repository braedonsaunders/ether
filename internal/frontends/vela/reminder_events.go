package vela

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"golang.org/x/text/language"
)

// Only the generation and next deadline are shared. Each writer authorizes
// and renders its own snapshot, including device binding and language.
type liveListeners struct {
	sync.Mutex
	viewers map[int64]*liveListener
}
type liveListener struct {
	count      int
	generation uint64
	next       time.Time
}

func (i *instance) NotifyLiveLineupChanged(viewer int64) {
	h := &i.listeners
	h.Lock()
	defer h.Unlock()
	for id, l := range h.viewers {
		if viewer == 0 || id == viewer {
			l.generation++
			l.next = time.Time{}
		}
	}
}

func (i *instance) listenReminders(r *http.Request, viewer int64) (func(http.ResponseWriter, http.Flusher) error, func()) {
	svc, ok := i.host.LiveTV.(frontend.LiveReminderService)
	if !ok || r.URL.Query().Get("reminders") != "1" {
		return nil, func() {}
	}
	h := &i.listeners
	h.Lock()
	if h.viewers == nil {
		h.viewers = map[int64]*liveListener{}
	}
	l := h.viewers[viewer]
	if l == nil {
		l = &liveListener{generation: 1}
		h.viewers[viewer] = l
	}
	l.count++
	h.Unlock()
	var seen uint64
	device := requestDevice(r)
	_, locale := language.MatchStrings(downloadLocaleMatcher, device.Language)
	send := func(w http.ResponseWriter, flush http.Flusher) error {
		h.Lock()
		if !l.next.IsZero() && !i.serverNow().Before(l.next) {
			l.generation++
			l.next = time.Time{}
		}
		gen := l.generation
		h.Unlock()
		if seen == gen {
			return nil
		}
		ctx := frontend.WithFreshRequestMemo(r.Context())
		v, _, err := i.resolveViewer(r.WithContext(ctx))
		if err != nil || v.ID != viewer {
			return frontend.ErrUnauthorized
		}
		result := frontend.ReminderResult{Now: i.serverNow()}
		if i.liveTVAvailable(ctx, v) {
			result, err = svc.LiveReminders(ctx, v, frontend.ReminderRequest{Action: "snapshot", Device: device.ID})
			if err != nil {
				return err
			}
		}
		h.Lock()
		if gen != l.generation {
			h.Unlock()
			return nil
		}
		seen = gen
		// Two screens can read opposite sides of the same warning boundary.
		// The later snapshot must not hide the earlier screen's deadline.
		if l.next.IsZero() || !result.Next.IsZero() && result.Next.Before(l.next) {
			l.next = result.Next
		}
		h.Unlock()
		data, err := json.Marshal(reminderSnapshot(result, locale))
		if err != nil {
			return err
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err = fmt.Fprintf(w, "event: reminder\ndata: %s\n\n", data); err == nil {
			flush.Flush()
		}
		return err
	}
	return send, func() {
		h.Lock()
		defer h.Unlock()
		l.count--
		if l.count == 0 {
			delete(h.viewers, viewer)
		}
	}
}

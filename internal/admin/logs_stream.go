package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Subscribe before taking the snapshot: IDs let the console discard overlap.
// Queues are bounded and a slow reader reconnects for a fresh snapshot.
// Entries are filtered like GET /api/logs (level, q, category, component);
// a "facets" event refreshes the category and component counts at most
// every two seconds while records arrive.
func (h *Handler) handleLogsStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		return
	}
	filter := LogFilterFromQuery(r.URL.Query())
	match := filter.matcher()
	ch := make(chan LogEntry, 128)
	h.logs.mu.Lock()
	if h.logs.subs == nil {
		h.logs.subs = make(map[chan LogEntry]struct{})
	}
	h.logs.subs[ch] = struct{}{}
	h.logs.mu.Unlock()
	defer func() {
		h.logs.mu.Lock()
		delete(h.logs.subs, ch)
		h.logs.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(kind string, data any) bool {
		body, err := json.Marshal(data)
		if err != nil {
			return false
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, body)
		fl.Flush()
		return err == nil
	}
	snapshot := func() bool {
		categories, components := h.logs.Facets(filter)
		return send("snapshot", map[string]any{"entries": h.logs.Query(1000, filter), "total": h.logs.Len(), "categories": categories, "components": components})
	}
	if !snapshot() {
		return
	}
	beat := time.NewTicker(25 * time.Second)
	defer beat.Stop()
	facets := time.NewTicker(2 * time.Second)
	defer facets.Stop()
	dirty := false
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if e.ID == 0 {
				dirty = false
				if !snapshot() {
					return
				}
				continue
			}
			dirty = true
			if !match.match(e, false, false) {
				continue
			}
			if !send("entry", map[string]any{"entry": e, "total": h.logs.Len()}) {
				return
			}
		case <-facets.C:
			if !dirty {
				continue
			}
			dirty = false
			categories, components := h.logs.Facets(filter)
			if !send("facets", map[string]any{"categories": categories, "components": components, "total": h.logs.Len()}) {
				return
			}
		case <-beat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

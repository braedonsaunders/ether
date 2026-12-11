package admin

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/logcategory"
)

// LogEntry is one captured log record.
type LogEntry struct {
	ID       uint64            `json:"id"`
	Time     time.Time         `json:"time"`
	Level    string            `json:"level"`
	Category string            `json:"category"`
	Message  string            `json:"message"`
	Attrs    map[string]string `json:"attrs,omitempty"`
}

// LogBuffer is a concurrency-safe ring of recent log records. It backs the
// Logs page; install its Handler (usually teed with the console handler
// via TeeHandler) as the server logger.
type LogBuffer struct {
	mu         sync.Mutex
	entries    []LogEntry
	next       int
	full       bool
	cap        int
	sequence   uint64
	subs       map[chan LogEntry]struct{}
	categories logIndex
	components logIndex
}

type logIndex map[string]map[int]struct{}

func (idx logIndex) add(key string, slot int) {
	if key == "" {
		return
	}
	if idx[key] == nil {
		idx[key] = make(map[int]struct{})
	}
	idx[key][slot] = struct{}{}
}

func (idx logIndex) remove(key string, slot int) {
	delete(idx[key], slot)
	if len(idx[key]) == 0 {
		delete(idx, key)
	}
}

// NewLogBuffer creates a ring holding at most capacity entries
// (default 2000 when capacity <= 0).
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = 2000
	}
	return &LogBuffer{entries: make([]LogEntry, capacity), cap: capacity, categories: make(logIndex), components: make(logIndex)}
}

// Add appends an entry, evicting the oldest when full.
func (b *LogBuffer) Add(e LogEntry) {
	if e.Category == "" {
		e.Category = string(logcategory.Of(e.Message, e.Attrs))
	}
	b.mu.Lock()
	if b.full {
		old := b.entries[b.next]
		b.categories.remove(old.Category, b.next)
		b.components.remove(old.Attrs["component"], b.next)
	}
	b.sequence++
	e.ID = b.sequence
	b.entries[b.next] = e
	b.categories.add(e.Category, b.next)
	b.components.add(e.Attrs["component"], b.next)
	for ch := range b.subs {
		select {
		case ch <- e:
		default:
			close(ch)
			delete(b.subs, ch)
		}
	}
	b.next++
	if b.next >= b.cap {
		b.next = 0
		b.full = true
	}
	b.mu.Unlock()
}

// Len reports how many entries are retained.
func (b *LogBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.full {
		return b.cap
	}
	return b.next
}

// Clear drops all entries.
func (b *LogBuffer) Clear() {
	b.mu.Lock()
	b.next, b.full = 0, false
	clear(b.categories)
	clear(b.components)
	for ch := range b.subs {
		select {
		case ch <- LogEntry{}:
		default:
			close(ch)
			delete(b.subs, ch)
		}
	}
	for i := range b.entries {
		b.entries[i] = LogEntry{}
	}
	b.mu.Unlock()
}

// Entries returns up to limit entries, oldest first. level filters to that
// level or more severe ("info" includes warn+error); q is a
// case-insensitive substring over message and attrs. Empty filters match all.
func (b *LogBuffer) Entries(limit int, level, q string) []LogEntry {
	return b.query(limit, newLogFilter(level, q))
}

func (b *LogBuffer) componentNames() []string {
	b.mu.Lock()
	names := make([]string, 0, len(b.components))
	for name := range b.components {
		names = append(names, name)
	}
	b.mu.Unlock()
	slices.Sort(names)
	return names
}

func (b *LogBuffer) candidates(filter logFilter) []LogEntry {
	b.mu.Lock()
	if len(filter.categories) != 0 || len(filter.components) != 0 {
		idx, keys := b.categories, filter.categories
		if len(keys) == 0 || (len(filter.components) != 0 && b.components.count(filter.components) < idx.count(keys)) {
			idx, keys = b.components, filter.components
		}
		entries := make([]LogEntry, 0, idx.count(keys))
		for key := range keys {
			for slot := range idx[key] {
				entries = append(entries, b.entries[slot])
			}
		}
		b.mu.Unlock()
		slices.SortFunc(entries, func(first, second LogEntry) int { return cmp.Compare(first.ID, second.ID) })
		return entries
	}
	ordered := make([]LogEntry, 0, b.cap)
	if b.full {
		ordered = append(ordered, b.entries[b.next:]...)
		ordered = append(ordered, b.entries[:b.next]...)
	} else {
		ordered = append(ordered, b.entries[:b.next]...)
	}
	b.mu.Unlock()
	return ordered
}

func (idx logIndex) count(keys map[string]bool) int {
	count := 0
	for key := range keys {
		count += len(idx[key])
	}
	return count
}

func (b *LogBuffer) query(limit int, filter logFilter) []LogEntry {
	entries := b.candidates(filter)
	out := entries[:0]
	for _, e := range entries {
		if filter.matches(e) {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Window returns the retained entries logged between from and to (inclusive),
// oldest first, that keep returns true for, at most limit of them (the most
// recent win). It copies only the matches and never blocks writers for long.
func (b *LogBuffer) Window(from, to time.Time, limit int, keep func(LogEntry) bool) []LogEntry {
	if limit <= 0 {
		return nil
	}
	b.mu.Lock()
	n := b.next
	if b.full {
		n = b.cap
	}
	var out []LogEntry
	for i := 0; i < n; i++ {
		idx := i
		if b.full {
			idx = (b.next + i) % b.cap
		}
		e := b.entries[idx]
		if e.Time.Before(from) || e.Time.After(to) {
			continue
		}
		if keep == nil || keep(e) {
			out = append(out, e)
		}
	}
	b.mu.Unlock()
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func entryMatches(e LogEntry, qLower string) bool {
	if strings.Contains(strings.ToLower(e.Message), qLower) {
		return true
	}
	for k, v := range e.Attrs {
		if strings.Contains(strings.ToLower(k+"="+v), qLower) {
			return true
		}
	}
	return false
}

func levelRank(level string) int {
	switch strings.ToUpper(level) {
	case "DEBUG":
		return 0
	case "INFO":
		return 1
	case "WARN":
		return 2
	case "ERROR":
		return 3
	}
	return 1
}

func parseLevel(level string) *int {
	if strings.TrimSpace(level) == "" {
		return nil
	}
	r := levelRank(level)
	return &r
}

// Handler returns an slog.Handler that records into the buffer at
// slog.LevelDebug and above.
func (b *LogBuffer) Handler() slog.Handler {
	return &logHandler{buf: b, level: slog.LevelDebug}
}

type logHandler struct {
	buf   *LogBuffer
	level slog.Level
	attrs []slog.Attr
	group string
}

func (h *logHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level }

func (h *logHandler) Handle(_ context.Context, rec slog.Record) error {
	attrs := map[string]string{}
	for _, a := range h.attrs {
		flattenAttr(attrs, h.group, a)
	}
	rec.Attrs(func(a slog.Attr) bool {
		flattenAttr(attrs, h.group, a)
		return true
	})
	h.buf.Add(LogEntry{
		Time:    rec.Time,
		Level:   rec.Level.String(),
		Message: rec.Message,
		Attrs:   attrs,
	})
	return nil
}

func flattenAttr(dst map[string]string, prefix string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	key := a.Key
	if prefix != "" {
		key = prefix + "." + key
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, child := range a.Value.Group() {
			flattenAttr(dst, key, child)
		}
		return
	}
	dst[key] = fmt.Sprint(a.Value.Any())
}

func (h *logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	cloned := *h
	cloned.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &cloned
}

func (h *logHandler) WithGroup(name string) slog.Handler {
	cloned := *h
	if cloned.group == "" {
		cloned.group = name
	} else {
		cloned.group = cloned.group + "." + name
	}
	return &cloned
}

// teeHandler forwards each record to several handlers.
type teeHandler struct{ handlers []slog.Handler }

// TeeHandler returns an slog.Handler that writes to next and records into
// buf (e.g. console + in-memory ring for the Logs page).
func TeeHandler(next slog.Handler, buf *LogBuffer) slog.Handler {
	hs := []slog.Handler{}
	if next != nil {
		hs = append(hs, next)
	}
	if buf != nil {
		hs = append(hs, buf.Handler())
	}
	return &teeHandler{handlers: hs}
}

func (t *teeHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range t.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (t *teeHandler) Handle(ctx context.Context, rec slog.Record) error {
	var firstErr error
	for _, h := range t.handlers {
		if h.Enabled(ctx, rec.Level) {
			if err := h.Handle(ctx, rec); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (t *teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	hs := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		hs[i] = h.WithAttrs(attrs)
	}
	return &teeHandler{handlers: hs}
}

func (t *teeHandler) WithGroup(name string) slog.Handler {
	hs := make([]slog.Handler, len(t.handlers))
	for i, h := range t.handlers {
		hs[i] = h.WithGroup(name)
	}
	return &teeHandler{handlers: hs}
}

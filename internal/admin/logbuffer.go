package admin

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/logcategory"
)

// LogEntry is one captured log record. Category is the logcategory bucket
// the Logs page sorts it into, derived when the record is added.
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
	mu       sync.Mutex
	entries  []LogEntry
	next     int
	full     bool
	cap      int
	sequence uint64
	subs     map[chan LogEntry]struct{}
}

// NewLogBuffer creates a ring holding at most capacity entries
// (default 2000 when capacity <= 0).
func NewLogBuffer(capacity int) *LogBuffer {
	if capacity <= 0 {
		capacity = 2000
	}
	return &LogBuffer{entries: make([]LogEntry, capacity), cap: capacity}
}

// Add appends an entry, evicting the oldest when full. An entry without a
// category gets one from its message and attributes.
func (b *LogBuffer) Add(e LogEntry) {
	if e.Category == "" {
		e.Category = string(logcategory.Of(e.Message, e.Attrs))
	}
	b.mu.Lock()
	b.sequence++
	e.ID = b.sequence
	b.entries[b.next] = e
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
	return b.Query(limit, LogFilter{Level: level, Query: q})
}

// LogFilter narrows the Logs page. Every set field must match: Level is the
// minimum level, Query a case-insensitive substring over message and attrs,
// Categories the logcategory buckets and Components the exact component
// attribute values (any of each list).
type LogFilter struct {
	Level      string
	Query      string
	Categories []string
	Components []string
}

// LogFacet counts the retained entries in one category or component.
type LogFacet struct {
	Category  string `json:"category,omitempty"`
	Component string `json:"component,omitempty"`
	Count     int    `json:"count"`
}

// logMatcher is a LogFilter prepared for matching many entries.
type logMatcher struct {
	minLevel   *int
	query      string
	categories map[string]bool
	components map[string]bool
}

func (f LogFilter) matcher() logMatcher {
	m := logMatcher{minLevel: parseLevel(f.Level), query: strings.ToLower(strings.TrimSpace(f.Query))}
	for _, c := range f.Categories {
		if known, ok := logcategory.Parse(c); ok {
			if m.categories == nil {
				m.categories = map[string]bool{}
			}
			m.categories[string(known)] = true
		}
	}
	for _, c := range f.Components {
		if c = strings.TrimSpace(c); c != "" {
			if m.components == nil {
				m.components = map[string]bool{}
			}
			m.components[c] = true
		}
	}
	return m
}

// match reports whether e passes the filter. skipCategory and skipComponent
// ignore that part, for counting a facet under the other filters.
func (m logMatcher) match(e LogEntry, skipCategory, skipComponent bool) bool {
	if m.minLevel != nil && levelRank(e.Level) < *m.minLevel {
		return false
	}
	if !skipCategory && m.categories != nil && !m.categories[e.Category] {
		return false
	}
	if !skipComponent && m.components != nil && !m.components[e.Attrs["component"]] {
		return false
	}
	return m.query == "" || entryMatches(e, m.query)
}

// ordered copies the retained entries, oldest first.
func (b *LogBuffer) ordered() []LogEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	ordered := make([]LogEntry, 0, b.cap)
	if b.full {
		ordered = append(ordered, b.entries[b.next:]...)
		ordered = append(ordered, b.entries[:b.next]...)
	} else {
		ordered = append(ordered, b.entries[:b.next]...)
	}
	return ordered
}

// Query returns up to limit entries matching f, oldest first (the newest
// when more match).
func (b *LogBuffer) Query(limit int, f LogFilter) []LogEntry {
	ordered := b.ordered()
	m := f.matcher()
	out := ordered[:0:0]
	for _, e := range ordered {
		if m.match(e, false, false) {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Facets counts retained entries per category (every category, in display
// order, zeros included) and per component attribute (present ones only,
// busiest first). Each count applies f except its own list, so picking a
// category still shows what the others hold.
func (b *LogBuffer) Facets(f LogFilter) (categories, components []LogFacet) {
	m := f.matcher()
	byCategory := map[string]int{}
	byComponent := map[string]int{}
	for _, e := range b.ordered() {
		if m.match(e, true, false) {
			byCategory[e.Category]++
		}
		if c := e.Attrs["component"]; c != "" && m.match(e, false, true) {
			byComponent[c]++
		}
	}
	categories = make([]LogFacet, 0, len(logcategory.All))
	for _, c := range logcategory.All {
		categories = append(categories, LogFacet{Category: string(c), Count: byCategory[string(c)]})
	}
	components = make([]LogFacet, 0, len(byComponent))
	for c, n := range byComponent {
		components = append(components, LogFacet{Component: c, Count: n})
	}
	slices.SortFunc(components, func(x, y LogFacet) int {
		if x.Count != y.Count {
			return y.Count - x.Count
		}
		return strings.Compare(x.Component, y.Component)
	})
	return categories, components
}

// LogFilterFromQuery reads the Logs page filter from URL parameters: level,
// q, and category / component, each repeatable or comma-separated.
func LogFilterFromQuery(values map[string][]string) LogFilter {
	first := func(key string) string {
		if v := values[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	return LogFilter{
		Level:      first("level"),
		Query:      first("q"),
		Categories: splitList(values["category"]),
		Components: splitList(values["component"]),
	}
}

func splitList(values []string) []string {
	var out []string
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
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

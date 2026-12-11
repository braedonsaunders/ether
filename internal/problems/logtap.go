package problems

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// LogRecord is one error-level server log record, already redacted by the
// log stack's redaction layer.
type LogRecord struct {
	At      time.Time
	Message string
	// Component is the record's "component" attribute, when it has one.
	Component string
	// Session is the play session the record belongs to, when it names one.
	Session string
	Attrs   string
}

const (
	logRingSize     = 2000
	logPendingSize  = 32
	maxLogAttrBytes = 600
)

// LogTap reads the server log stream without changing it: it keeps the
// recent warnings and errors for timelines and hands error records to a
// sink. It sees records whatever the configured log level, because it
// sits beside the sinks rather than behind their level.
type LogTap struct {
	mu      sync.Mutex
	ring    []LogLine
	next    int
	sink    func(LogRecord)
	pending []LogRecord
}

// NewLogTap returns an empty tap.
func NewLogTap() *LogTap {
	return &LogTap{ring: make([]LogLine, 0, logRingSize)}
}

// SetSink starts handing error records to sink, first the ones logged
// before it was set (a few, from startup).
func (t *LogTap) SetSink(sink func(LogRecord)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.sink = sink
	pending := t.pending
	t.pending = nil
	t.mu.Unlock()
	if sink == nil {
		return
	}
	for _, r := range pending {
		sink(r)
	}
}

// Wrap returns a handler that passes every record to next unchanged.
func (t *LogTap) Wrap(next slog.Handler) slog.Handler {
	if t == nil {
		return next
	}
	return &tapHandler{tap: t, next: next}
}

// Related returns up to max recent warning and error lines logged within
// window of at that mention any of terms (case-insensitive), oldest first.
func (t *LogTap) Related(terms []string, at time.Time, window time.Duration, max int) []LogLine {
	if t == nil || max <= 0 {
		return nil
	}
	var wanted []string
	for _, term := range terms {
		if term = strings.ToLower(strings.TrimSpace(term)); len(term) >= 3 {
			wanted = append(wanted, term)
		}
	}
	if len(wanted) == 0 {
		return nil
	}
	from, to := at.Add(-window), at.Add(5*time.Second)
	t.mu.Lock()
	lines := slices.Clone(t.ring)
	start := t.next
	t.mu.Unlock()
	var out []LogLine
	for i := range lines {
		line := lines[(start+i)%len(lines)]
		if line.At.Before(from) || line.At.After(to) {
			continue
		}
		text := strings.ToLower(line.Message + " " + line.Attrs)
		for _, term := range wanted {
			if strings.Contains(text, term) {
				out = append(out, line)
				break
			}
		}
	}
	if len(out) > max {
		out = out[len(out)-max:]
	}
	return out
}

func (t *LogTap) observe(rec LogRecord, level slog.Level) {
	line := LogLine{At: rec.At, Level: levelName(level), Message: clip(rec.Message, maxText), Attrs: rec.Attrs}
	t.mu.Lock()
	if len(t.ring) < logRingSize {
		t.ring = append(t.ring, line)
	} else {
		t.ring[t.next] = line
		t.next = (t.next + 1) % logRingSize
	}
	sink := t.sink
	if level >= slog.LevelError && sink == nil && len(t.pending) < logPendingSize {
		t.pending = append(t.pending, rec)
	}
	t.mu.Unlock()
	if level >= slog.LevelError && sink != nil {
		sink(rec)
	}
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warn"
	case l >= slog.LevelInfo:
		return "info"
	}
	return "debug"
}

type tapHandler struct {
	tap       *LogTap
	next      slog.Handler
	group     string
	attrs     []string
	component string
	session   string
}

// Enabled always takes warnings and errors, so they are seen even when the
// server logs less.
func (h *tapHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn || h.next.Enabled(ctx, l)
}

func (h *tapHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		rec := LogRecord{At: r.Time, Message: r.Message, Component: h.component, Session: h.session}
		if rec.At.IsZero() {
			rec.At = time.Now()
		}
		parts := slices.Clone(h.attrs)
		r.Attrs(func(a slog.Attr) bool {
			parts = h.collect(parts, &rec, h.group, a)
			return true
		})
		rec.Attrs = joinAttrs(parts)
		h.tap.observe(rec, r.Level)
	}
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h *tapHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := &tapHandler{tap: h.tap, next: h.next.WithAttrs(as), group: h.group, attrs: slices.Clone(h.attrs), component: h.component, session: h.session}
	rec := LogRecord{Component: out.component, Session: out.session}
	for _, a := range as {
		out.attrs = h.collect(out.attrs, &rec, h.group, a)
	}
	out.component, out.session = rec.Component, rec.Session
	return out
}

func (h *tapHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	group := name
	if h.group != "" {
		group = h.group + "." + name
	}
	return &tapHandler{tap: h.tap, next: h.next.WithGroup(name), group: group, attrs: slices.Clone(h.attrs), component: h.component, session: h.session}
}

// collect formats a as key=value under group and notes the component and
// session attributes.
func (h *tapHandler) collect(parts []string, rec *LogRecord, group string, a slog.Attr) []string {
	v := a.Value.Resolve()
	key := a.Key
	if group != "" {
		key = group + "." + key
	}
	if v.Kind() == slog.KindGroup {
		for _, inner := range v.Group() {
			parts = h.collect(parts, rec, key, inner)
		}
		return parts
	}
	value := v.String()
	switch key {
	case "component":
		rec.Component = value
	case "session", "sessionId", "session_id", "play", "playId":
		rec.Session = value
	}
	if key == "" || value == "" {
		return parts
	}
	return append(parts, key+"="+clip(value, 200))
}

func joinAttrs(parts []string) string {
	s := strings.Join(parts, " ")
	if len(s) > maxLogAttrBytes {
		s = clip(s, maxLogAttrBytes)
	}
	return s
}

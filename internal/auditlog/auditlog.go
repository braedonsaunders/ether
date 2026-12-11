// Package auditlog keeps Ether's audit log: every change made through the
// owner console and every event that matters, stored so the owner can search
// and filter what happened.
//
// It never stores request bodies. Console entries carry the route, the path
// pattern and the result; event entries carry approved fields after the
// event schema has masked its secret fields.
package auditlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("auditlog", 1, `
CREATE TABLE audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at_ms INTEGER NOT NULL,
	category TEXT NOT NULL,
	action TEXT NOT NULL,
	label TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	actor_id INTEGER NOT NULL DEFAULT 0,
	target TEXT NOT NULL DEFAULT '',
	status INTEGER NOT NULL DEFAULT 0,
	details TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at_ms);
CREATE INDEX audit_log_category ON audit_log(category, id);
`)
}

// Categories group entries for filtering. Events use their domain (the first
// part of the event type); console changes use CategoryConsole.
const (
	CategoryConsole = "console"
	CategoryPlugin  = "plugin"
)

// Bounds keep one entry and the whole log small.
const (
	MaxDetailsBytes = 8 << 10
	maxText         = 300
	DefaultLimit    = 50
	MaxLimit        = 200
	// DefaultRetention is how long entries are kept.
	DefaultRetention = 90 * 24 * time.Hour
	// MaxEntries caps the log; the oldest entries go first.
	MaxEntries = 200_000
	pruneEvery = time.Hour
)

// Entry is one line of the log.
type Entry struct {
	ID       int64           `json:"id"`
	At       time.Time       `json:"at"`
	Category string          `json:"category"`
	Action   string          `json:"action"`
	Label    string          `json:"label"`
	Actor    string          `json:"actor,omitempty"`
	ActorID  int64           `json:"actorId,omitempty"`
	Target   string          `json:"target,omitempty"`
	Status   int             `json:"status,omitempty"`
	Details  json.RawMessage `json:"details,omitempty"`
}

// Query selects a page of entries, newest first.
type Query struct {
	// Q matches label, action, actor, target and details, ignoring case.
	Q string
	// Categories keeps entries in any of these categories; empty keeps all.
	Categories []string
	// Before returns entries older than this id (the previous page's Next).
	Before int64
	Limit  int
}

// CategoryCount is how many entries one category holds.
type CategoryCount struct {
	Category string `json:"category"`
	Count    int64  `json:"count"`
}

// Page is one page of results.
type Page struct {
	Entries    []Entry         `json:"entries"`
	Next       int64           `json:"next,omitempty"`
	Categories []CategoryCount `json:"categories"`
}

// Store reads and writes the log.
type Store struct {
	db        *sql.DB
	now       func() time.Time
	retention time.Duration

	mu      sync.Mutex
	queue   chan Entry
	done    chan struct{}
	closed  bool
	dropped atomic.Uint64
}

// NewStore returns a Store on db.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, retention: DefaultRetention}
}

// Add stores one entry. Console and bus producers use Record.
func (s *Store) Add(ctx context.Context, e Entry) error {
	return s.addBatch(ctx, []Entry{e})
}

func (s *Store) addBatch(ctx context.Context, batch []Entry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "audit-log"); err != nil {
		return err
	}
	for _, e := range batch {
		if e.At.IsZero() {
			e.At = s.now()
		}
		details := ""
		if len(e.Details) > 0 && len(e.Details) <= MaxDetailsBytes && json.Valid(e.Details) {
			details = string(e.Details)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO audit_log(at_ms, category, action, label, actor, actor_id, target, status, details)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.At.UnixMilli(), clip(e.Category, 40), clip(e.Action, maxText), clip(e.Label, maxText),
			clip(e.Actor, 80), e.ActorID, clip(e.Target, maxText), e.Status, details); err != nil {
			return err
		}
	}
	// MAX(id) uses the primary key index. Using the id window keeps the
	// row count bounded even when expiry has already left gaps.
	if _, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE id <= (SELECT MAX(id) FROM audit_log) - ?`, MaxEntries); err != nil {
		return err
	}
	return tx.Commit()
}

// Record enqueues an entry for the background writer. A full queue sheds
// entries and reports how many were lost without blocking either producer.
func (s *Store) Record(e Entry) {
	if e.At.IsZero() {
		e.At = s.now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.startLocked()
	select {
	case s.queue <- e:
	default:
		s.dropped.Add(1)
	}
}

func (s *Store) startLocked() {
	if s.queue == nil {
		s.queue = make(chan Entry, 2048)
		s.done = make(chan struct{})
		go s.writeLoop(s.queue, s.done)
	}
}

// Start runs retention even while no events arrive.
func (s *Store) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.startLocked()
	}
}

// Close flushes pending entries before the database closes.
func (s *Store) Close() {
	s.mu.Lock()
	if !s.closed && s.queue != nil {
		close(s.queue)
	}
	s.closed = true
	done := s.done
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (s *Store) writeLoop(queue <-chan Entry, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()
	prune := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.Prune(ctx); err != nil {
			slog.Warn("Audit log retention failed", "error", err)
		}
	}
	prune()
	batch := make([]Entry, 0, 64)
	for {
		select {
		case <-ticker.C:
			prune()
		case e, ok := <-queue:
			if !ok {
				return
			}
			batch = append(batch[:0], e)
		drain:
			for len(batch) < cap(batch) {
				select {
				case e, ok := <-queue:
					if !ok {
						break drain
					}
					batch = append(batch, e)
				default:
					break drain
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := s.addBatch(ctx, batch)
			cancel()
			if err != nil {
				slog.Warn("Audit log write failed", "entries", len(batch), "error", err)
			}
			if n := s.dropped.Swap(0); n > 0 {
				slog.Warn("Audit log queue was full", "dropped", n)
			}
		}
	}
}

// List returns one page of entries, newest first, plus the size of every
// category so the console can show its filters.
func (s *Store) List(ctx context.Context, q Query) (Page, error) {
	page := Page{Entries: []Entry{}, Categories: []CategoryCount{}}
	if s == nil || s.db == nil {
		return page, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	where := []string{"at_ms >= ?"}
	args := []any{s.now().Add(-s.retention).UnixMilli()}
	var cats []string
	for _, c := range q.Categories {
		if c = strings.TrimSpace(c); c != "" && !slices.Contains(cats, c) && len(cats) < 50 {
			cats = append(cats, c)
		}
	}
	if len(cats) > 0 {
		where = append(where, "category IN ("+strings.TrimSuffix(strings.Repeat("?,", len(cats)), ",")+")")
		for _, c := range cats {
			args = append(args, c)
		}
	}
	if q.Before > 0 {
		where = append(where, "id < ?")
		args = append(args, q.Before)
	}
	if text := strings.ToLower(strings.TrimSpace(q.Q)); text != "" {
		like := "%" + escapeLike(clip(text, 200)) + "%"
		var ors []string
		for _, col := range []string{"label", "action", "actor", "target", "details"} {
			ors = append(ors, "LOWER("+col+") LIKE ? ESCAPE '\\'")
			args = append(args, like)
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	query := `SELECT id, at_ms, category, action, label, actor, actor_id, target, status, details FROM audit_log`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Entry
		var atMS int64
		var details string
		if err := rows.Scan(&e.ID, &atMS, &e.Category, &e.Action, &e.Label, &e.Actor, &e.ActorID, &e.Target, &e.Status, &details); err != nil {
			return page, err
		}
		e.At = time.UnixMilli(atMS).UTC()
		if details != "" {
			e.Details = json.RawMessage(details)
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		page.Next = page.Entries[limit-1].ID
	}
	counts, err := s.db.QueryContext(ctx, `SELECT category, COUNT(*) FROM audit_log WHERE at_ms >= ? GROUP BY category ORDER BY category`, s.now().Add(-s.retention).UnixMilli())
	if err != nil {
		return page, err
	}
	defer counts.Close()
	for counts.Next() {
		var c CategoryCount
		if err := counts.Scan(&c.Category, &c.Count); err != nil {
			return page, err
		}
		page.Categories = append(page.Categories, c)
	}
	return page, counts.Err()
}

// Prune removes entries older than the retention and beyond MaxEntries.
func (s *Store) Prune(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	cutoff := s.now().Add(-s.retention).UnixMilli()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_log WHERE at_ms < ?`, cutoff); err != nil {
		return err
	}
	var maxID sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM audit_log`).Scan(&maxID); err != nil {
		return err
	}
	if maxID.Valid && maxID.Int64 > MaxEntries {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_log WHERE id <= ?`, maxID.Int64-MaxEntries); err != nil {
			return err
		}
	}
	return nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

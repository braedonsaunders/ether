// Package problems groups what goes wrong on the server into situations the
// owner can look into: plays that failed, source trouble (indexer limits,
// debrid slow-downs, outages), server errors and viewer reports.
//
// Detectors hand the Engine Signals. Repeats of one cause fold into one
// situation with a timeline of occurrences; a resolved situation that
// happens again reopens and keeps its history. Situations live in the
// shared database, so every node of a cluster adds to the same ones. The
// engine records off the request path: Observe queues and drops when the
// queue is full, so detection never slows playback.
package problems

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("problems", 1, `
CREATE TABLE problems_situations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	situation_key TEXT NOT NULL,
	category TEXT NOT NULL,
	cause TEXT NOT NULL,
	subject TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	severity TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'open',
	occurrences INTEGER NOT NULL DEFAULT 0,
	recurrences INTEGER NOT NULL DEFAULT 0,
	first_seen_ms INTEGER NOT NULL,
	last_seen_ms INTEGER NOT NULL,
	status_at_ms INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	affected TEXT NOT NULL DEFAULT '{}'
);
CREATE UNIQUE INDEX problems_situations_key ON problems_situations(situation_key);
CREATE INDEX problems_situations_status ON problems_situations(status, last_seen_ms);
CREATE TABLE problems_occurrences (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	situation_id INTEGER NOT NULL,
	at_ms INTEGER NOT NULL,
	kind TEXT NOT NULL DEFAULT 'occurrence',
	repeats INTEGER NOT NULL DEFAULT 1,
	summary TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	viewer_id INTEGER NOT NULL DEFAULT 0,
	viewer TEXT NOT NULL DEFAULT '',
	rating_key INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL DEFAULT '',
	release_id TEXT NOT NULL DEFAULT '',
	details TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX problems_occurrences_situation ON problems_occurrences(situation_id, id);
CREATE INDEX problems_occurrences_title ON problems_occurrences(rating_key);
CREATE INDEX problems_occurrences_release ON problems_occurrences(release_id);
`)
	// An occurrence names the viewer it happened to; a merged viewer keeps
	// the history and a purged one loses it.
	store.RegisterViewerTable("problems", "problems_occurrences", "viewer_id", store.ViewerMergeUnion)
}

// Categories group situations on the Problems page.
const (
	CategoryPlayback = "playback"
	CategorySources  = "sources"
	CategoryServer   = "server"
	CategoryReports  = "reports"
)

// Severities, least to most urgent.
const (
	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityError    = "error"
	SeverityCritical = "critical"
)

// Statuses. A muted situation still counts what happens but never alerts.
const (
	StatusOpen     = "open"
	StatusResolved = "resolved"
	StatusMuted    = "muted"
)

// Occurrence kinds. Status changes are kept in the timeline too.
const (
	KindOccurrence = "occurrence"
	KindReopened   = "reopened"
	KindResolved   = "resolved"
	KindMuted      = "muted"
	KindUnmuted    = "unmuted"
)

// Bounds keep one situation and the whole store small.
const (
	// Retention is how long a resolved situation, and any occurrence, is kept.
	Retention = 90 * 24 * time.Hour
	// MaxOccurrences is how many timeline rows one situation keeps; older
	// ones go first. Counts keep growing.
	MaxOccurrences = 200
	// MaxSituations caps the store; the oldest resolved situations go first.
	MaxSituations = 5000
	// maxAffected caps each affected list (viewers, titles, devices, sources).
	maxAffected = 25
	maxText     = 300
	maxError    = 4000
	maxLogLines = 20
)

// ErrNotFound is a ref that names no situation.
var ErrNotFound = errors.New("problems: situation not found")

// ErrInvalidStatus is a status change the store does not know.
var ErrInvalidStatus = errors.New("problems: invalid status")

// Affected lists who and what a situation touched, most recent first.
type Affected struct {
	Viewers []string `json:"viewers,omitempty"`
	Titles  []string `json:"titles,omitempty"`
	Devices []string `json:"devices,omitempty"`
	Sources []string `json:"sources,omitempty"`
	Nodes   []string `json:"nodes,omitempty"`
}

// Situation is one grouped incident.
type Situation struct {
	ID       int64  `json:"id"`
	Ref      string `json:"ref"`
	Key      string `json:"key"`
	Category string `json:"category"`
	Cause    string `json:"cause"`
	Subject  string `json:"subject,omitempty"`
	Title    string `json:"title"`
	Severity string `json:"severity"`
	Status   string `json:"status"`
	// Count is how many times it happened; Recurrences how many times it
	// came back after being resolved.
	Count       int       `json:"count"`
	Recurrences int       `json:"recurrences,omitempty"`
	FirstSeen   time.Time `json:"firstSeen"`
	LastSeen    time.Time `json:"lastSeen"`
	StatusAt    time.Time `json:"statusAt,omitzero"`
	LastError   string    `json:"lastError,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	Affected    Affected  `json:"affected"`
}

// LogLine is one server log record kept with an occurrence.
type LogLine struct {
	At      time.Time `json:"at"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
	Attrs   string    `json:"attrs,omitempty"`
}

// Details are an occurrence's facts that are never searched.
type Details struct {
	Device    string    `json:"device,omitempty"`
	App       string    `json:"app,omitempty"`
	Release   string    `json:"release,omitempty"`
	Source    string    `json:"source,omitempty"`
	SessionID string    `json:"sessionId,omitempty"`
	Stage     string    `json:"stage,omitempty"`
	Node      string    `json:"node,omitempty"`
	Logs      []LogLine `json:"logs,omitempty"`
}

// Occurrence is one line of a situation's timeline.
type Occurrence struct {
	ID          int64     `json:"id"`
	SituationID int64     `json:"situationId"`
	At          time.Time `json:"at"`
	Kind        string    `json:"kind"`
	Repeats     int       `json:"repeats"`
	Summary     string    `json:"summary,omitempty"`
	Error       string    `json:"error,omitempty"`
	ViewerID    int64     `json:"viewerId,omitempty"`
	Viewer      string    `json:"viewer,omitempty"`
	RatingKey   int64     `json:"ratingKey,omitempty"`
	Title       string    `json:"title,omitempty"`
	ReleaseID   string    `json:"releaseId,omitempty"`
	Details     Details   `json:"details"`
}

// Signal is one observation a detector hands the engine.
type Signal struct {
	At       time.Time
	Category string
	// Cause is a stable id for what went wrong ("indexer-limit",
	// "play-failed"); Subject is the thing it happened to (an indexer, a
	// title). Together they key the situation.
	Cause    string
	Subject  string
	Title    string
	Severity string
	// Summary is this occurrence in one line; Error the full underlying
	// error, owner-only.
	Summary   string
	Error     string
	ViewerID  int64
	Viewer    string
	TitleName string
	RatingKey int64
	ReleaseID string
	Details   Details
	// Terms find related server log lines for the timeline.
	Terms []string
}

// Key is the situation key of s: category, cause and normalised subject.
func (s Signal) Key() string {
	return s.Category + "/" + s.Cause + "/" + NormalizeSubject(s.Subject)
}

// NormalizeSubject folds case and spacing so one thing keys one situation.
func NormalizeSubject(subject string) string {
	return strings.ToLower(strings.Join(strings.Fields(subject), " "))
}

// RefOf is the short reference viewers see ("P-12").
func RefOf(id int64) string {
	return "P-" + strconv.FormatInt(id, 10)
}

// ParseRef reads "P-12", "p12" or "12" back to an id.
func ParseRef(ref string) (int64, bool) {
	ref = strings.TrimSpace(ref)
	ref = strings.TrimPrefix(strings.TrimPrefix(ref, "P"), "p")
	ref = strings.TrimPrefix(ref, "-")
	id, err := strconv.ParseInt(ref, 10, 64)
	return id, err == nil && id > 0
}

var severityRank = map[string]int{SeverityInfo: 1, SeverityWarning: 2, SeverityError: 3, SeverityCritical: 4}

// SeverityRank orders severities; unknown ones rank lowest.
func SeverityRank(severity string) int { return severityRank[severity] }

func maxSeverity(a, b string) string {
	if SeverityRank(b) > SeverityRank(a) {
		return b
	}
	return a
}

func validCategory(c string) bool {
	switch c {
	case CategoryPlayback, CategorySources, CategoryServer, CategoryReports:
		return true
	}
	return false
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
	return s[:cut] + "…"
}

// prepend puts v first in list without repeating it, keeping at most max.
func prepend(list []string, v string, max int) []string {
	v = clip(v, 120)
	if v == "" {
		return list
	}
	out := make([]string, 0, min(len(list)+1, max))
	out = append(out, v)
	for _, x := range list {
		if len(out) >= max {
			break
		}
		if !strings.EqualFold(x, v) {
			out = append(out, x)
		}
	}
	return out
}

// Store reads and writes situations.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore returns a store on db. now may be nil.
func NewStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}
}

const situationColumns = `id,situation_key,category,cause,subject,title,severity,status,occurrences,recurrences,first_seen_ms,last_seen_ms,status_at_ms,last_error,summary,affected`

func scanSituation(row interface{ Scan(...any) error }) (Situation, error) {
	var s Situation
	var first, last, statusAt int64
	var affected string
	if err := row.Scan(&s.ID, &s.Key, &s.Category, &s.Cause, &s.Subject, &s.Title, &s.Severity, &s.Status, &s.Count, &s.Recurrences, &first, &last, &statusAt, &s.LastError, &s.Summary, &affected); err != nil {
		return s, err
	}
	s.Ref = RefOf(s.ID)
	s.FirstSeen = time.UnixMilli(first).UTC()
	s.LastSeen = time.UnixMilli(last).UTC()
	if statusAt > 0 {
		s.StatusAt = time.UnixMilli(statusAt).UTC()
	}
	_ = json.Unmarshal([]byte(affected), &s.Affected)
	return s, nil
}

const occurrenceColumns = `id,situation_id,at_ms,kind,repeats,summary,error,viewer_id,viewer,rating_key,title,release_id,details`

func scanOccurrence(row interface{ Scan(...any) error }) (Occurrence, error) {
	var o Occurrence
	var at int64
	var details string
	if err := row.Scan(&o.ID, &o.SituationID, &at, &o.Kind, &o.Repeats, &o.Summary, &o.Error, &o.ViewerID, &o.Viewer, &o.RatingKey, &o.Title, &o.ReleaseID, &details); err != nil {
		return o, err
	}
	o.At = time.UnixMilli(at).UTC()
	_ = json.Unmarshal([]byte(details), &o.Details)
	return o, nil
}

// batch is every signal for one key since the last write.
type batch struct {
	key     string
	signals []Signal
}

// change is what a write did to one situation.
type change struct {
	situation Situation
	opened    bool
	reopened  bool
}

// apply folds batches into their situations in one transaction. A batch's
// first signals become timeline rows; the rest only count.
func (s *Store) apply(ctx context.Context, batches []batch) ([]change, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "problems"); err != nil {
		return nil, err
	}
	out := make([]change, 0, len(batches))
	for _, b := range batches {
		if len(b.signals) == 0 {
			continue
		}
		c, err := s.applyOne(ctx, tx, b)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) applyOne(ctx context.Context, tx *sql.Tx, b batch) (change, error) {
	first := b.signals[0]
	last := b.signals[len(b.signals)-1]
	now := s.now().UTC()
	var c change
	sit, err := scanSituation(tx.QueryRowContext(ctx, `SELECT `+situationColumns+` FROM problems_situations WHERE situation_key=?`, b.key))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		at := cmp.Or(first.At, now)
		sit = Situation{
			Key: b.key, Category: first.Category, Cause: first.Cause, Subject: clip(first.Subject, maxText),
			Title: clip(first.Title, maxText), Severity: cmp.Or(first.Severity, SeverityWarning), Status: StatusOpen,
			FirstSeen: at, LastSeen: at,
		}
		affected, _ := json.Marshal(sit.Affected)
		if err := tx.QueryRowContext(ctx, `INSERT INTO problems_situations(situation_key,category,cause,subject,title,severity,status,occurrences,recurrences,first_seen_ms,last_seen_ms,status_at_ms,last_error,summary,affected)
			VALUES(?,?,?,?,?,?,?,0,0,?,?,?,'','',?) RETURNING id`,
			sit.Key, sit.Category, sit.Cause, sit.Subject, sit.Title, sit.Severity, StatusOpen, at.UnixMilli(), at.UnixMilli(), at.UnixMilli(), string(affected)).Scan(&sit.ID); err != nil {
			return c, err
		}
		sit.Ref = RefOf(sit.ID)
		c.opened = true
	case err != nil:
		return c, err
	}
	if sit.Status == StatusResolved {
		// It happened again: reopen, keep the history, say so.
		sit.Status = StatusOpen
		sit.Recurrences++
		sit.StatusAt = cmp.Or(first.At, now)
		c.reopened = true
		if err := insertOccurrence(ctx, tx, sit.ID, Occurrence{At: sit.StatusAt, Kind: KindReopened, Repeats: 1, Summary: "Happened again"}); err != nil {
			return c, err
		}
	}
	for i, sig := range b.signals {
		at := cmp.Or(sig.At, now)
		sit.Count++
		if at.After(sit.LastSeen) {
			sit.LastSeen = at
		}
		if at.Before(sit.FirstSeen) {
			sit.FirstSeen = at
		}
		sit.Severity = maxSeverity(sit.Severity, sig.Severity)
		if sig.Title != "" {
			sit.Title = clip(sig.Title, maxText)
		}
		sit.Affected.Viewers = prepend(sit.Affected.Viewers, sig.Viewer, maxAffected)
		sit.Affected.Titles = prepend(sit.Affected.Titles, sig.TitleName, maxAffected)
		sit.Affected.Devices = prepend(sit.Affected.Devices, deviceLabel(sig.Details), maxAffected)
		sit.Affected.Sources = prepend(sit.Affected.Sources, sig.Details.Source, maxAffected)
		sit.Affected.Nodes = prepend(sit.Affected.Nodes, sig.Details.Node, maxAffected)
		// The first few of a burst become timeline rows; the last one
		// carries how many more folded into it.
		if i < 3 || i == len(b.signals)-1 {
			repeats := 1
			if i == len(b.signals)-1 && i >= 3 {
				repeats = len(b.signals) - 3
			}
			if err := insertOccurrence(ctx, tx, sit.ID, occurrenceOf(sig, at, repeats)); err != nil {
				return c, err
			}
		}
	}
	if len(sit.Affected.Viewers) >= 3 && SeverityRank(sit.Severity) < SeverityRank(SeverityError) && sit.Category == CategoryPlayback {
		// Many viewers hit by one cause is louder than one.
		sit.Severity = SeverityError
	}
	if last.Error != "" {
		sit.LastError = clip(last.Error, maxError)
	}
	if last.Summary != "" {
		sit.Summary = clip(last.Summary, maxText)
	}
	affected, _ := json.Marshal(sit.Affected)
	if _, err := tx.ExecContext(ctx, `UPDATE problems_situations SET title=?,severity=?,status=?,occurrences=?,recurrences=?,first_seen_ms=?,last_seen_ms=?,status_at_ms=?,last_error=?,summary=?,affected=? WHERE id=?`,
		sit.Title, sit.Severity, sit.Status, sit.Count, sit.Recurrences, sit.FirstSeen.UnixMilli(), sit.LastSeen.UnixMilli(), unixMilli(sit.StatusAt), sit.LastError, sit.Summary, string(affected), sit.ID); err != nil {
		return c, err
	}
	if err := trimOccurrences(ctx, tx, sit.ID); err != nil {
		return c, err
	}
	c.situation = sit
	return c, nil
}

func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func deviceLabel(d Details) string {
	switch {
	case d.Device != "" && d.App != "" && !strings.EqualFold(d.Device, d.App):
		return d.Device + " (" + d.App + ")"
	case d.Device != "":
		return d.Device
	}
	return d.App
}

func occurrenceOf(sig Signal, at time.Time, repeats int) Occurrence {
	return Occurrence{
		At: at, Kind: KindOccurrence, Repeats: repeats, Summary: sig.Summary, Error: sig.Error,
		ViewerID: sig.ViewerID, Viewer: sig.Viewer, RatingKey: sig.RatingKey, Title: sig.TitleName,
		ReleaseID: sig.ReleaseID, Details: sig.Details,
	}
}

func insertOccurrence(ctx context.Context, tx *sql.Tx, situationID int64, o Occurrence) error {
	if len(o.Details.Logs) > maxLogLines {
		o.Details.Logs = o.Details.Logs[len(o.Details.Logs)-maxLogLines:]
	}
	details, _ := json.Marshal(o.Details)
	_, err := tx.ExecContext(ctx, `INSERT INTO problems_occurrences(situation_id,at_ms,kind,repeats,summary,error,viewer_id,viewer,rating_key,title,release_id,details) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		situationID, o.At.UnixMilli(), cmp.Or(o.Kind, KindOccurrence), max(1, o.Repeats), clip(o.Summary, maxText), clip(o.Error, maxError),
		o.ViewerID, clip(o.Viewer, 120), o.RatingKey, clip(o.Title, maxText), clip(o.ReleaseID, 200), string(details))
	return err
}

func trimOccurrences(ctx context.Context, tx *sql.Tx, situationID int64) error {
	var cutoff sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT id FROM problems_occurrences WHERE situation_id=? ORDER BY id DESC LIMIT 1 OFFSET ?`, situationID, MaxOccurrences).Scan(&cutoff)
	if errors.Is(err, sql.ErrNoRows) || !cutoff.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM problems_occurrences WHERE situation_id=? AND id<=?`, situationID, cutoff.Int64)
	return err
}

// Query selects situations for the Problems page.
type Query struct {
	// Status keeps one status; empty keeps all.
	Status   string
	Category string
	// Severity keeps this severity and worse.
	Severity string
	// Since keeps situations last seen at or after it.
	Since time.Time
	// Q matches the title, subject, error and affected lists.
	Q     string
	Limit int
}

// Counts are the open situations by severity, for badges and the health row.
type Counts struct {
	Open     int `json:"open"`
	Critical int `json:"critical"`
	Error    int `json:"error"`
	Warning  int `json:"warning"`
	Info     int `json:"info"`
	Muted    int `json:"muted"`
}

// List returns situations, the most recently seen first.
func (s *Store) List(ctx context.Context, q Query) ([]Situation, error) {
	where := []string{"1=1"}
	var args []any
	if q.Status != "" {
		where = append(where, "status=?")
		args = append(args, q.Status)
	}
	if q.Category != "" {
		where = append(where, "category=?")
		args = append(args, q.Category)
	}
	if !q.Since.IsZero() {
		where = append(where, "last_seen_ms>=?")
		args = append(args, q.Since.UnixMilli())
	}
	if rank := SeverityRank(q.Severity); rank > 1 {
		var allowed []string
		for sev, r := range severityRank {
			if r >= rank {
				allowed = append(allowed, "'"+sev+"'")
			}
		}
		slices.Sort(allowed)
		where = append(where, "severity IN ("+strings.Join(allowed, ",")+")")
	}
	if text := strings.ToLower(strings.TrimSpace(q.Q)); text != "" {
		if id, ok := ParseRef(text); ok && strings.HasPrefix(text, "p") {
			where = append(where, "id=?")
			args = append(args, id)
		} else {
			like := "%" + escapeLike(clip(text, 200)) + "%"
			var ors []string
			for _, col := range []string{"title", "subject", "last_error", "summary", "affected"} {
				ors = append(ors, "LOWER("+col+") LIKE ? ESCAPE '\\'")
				args = append(args, like)
			}
			where = append(where, "("+strings.Join(ors, " OR ")+")")
		}
	}
	limit := q.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+situationColumns+` FROM problems_situations WHERE `+strings.Join(where, " AND ")+` ORDER BY last_seen_ms DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Situation{}
	for rows.Next() {
		sit, err := scanSituation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sit)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Get returns one situation.
func (s *Store) Get(ctx context.Context, id int64) (Situation, error) {
	sit, err := scanSituation(s.db.QueryRowContext(ctx, `SELECT `+situationColumns+` FROM problems_situations WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return sit, ErrNotFound
	}
	return sit, err
}

// ByKey returns the situation for a key.
func (s *Store) ByKey(ctx context.Context, key string) (Situation, error) {
	sit, err := scanSituation(s.db.QueryRowContext(ctx, `SELECT `+situationColumns+` FROM problems_situations WHERE situation_key=?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return sit, ErrNotFound
	}
	return sit, err
}

// Occurrences returns a situation's timeline rows, oldest first.
func (s *Store) Occurrences(ctx context.Context, situationID int64) ([]Occurrence, error) {
	return s.occurrences(ctx, `situation_id=?`, situationID)
}

func (s *Store) occurrences(ctx context.Context, where string, args ...any) ([]Occurrence, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+occurrenceColumns+` FROM problems_occurrences WHERE `+where+` ORDER BY at_ms ASC, id ASC LIMIT 1000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Occurrence{}
	for rows.Next() {
		o, err := scanOccurrence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// Related lists other situations whose occurrences share a title or a
// release with situation id: a viewer report next to the plays that failed
// on the same version, say.
func (s *Store) Related(ctx context.Context, id int64) ([]Situation, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT o2.situation_id FROM problems_occurrences o1
		JOIN problems_occurrences o2 ON o2.situation_id<>o1.situation_id AND
			((o1.release_id<>'' AND o2.release_id=o1.release_id) OR (o1.rating_key<>0 AND o2.rating_key=o1.rating_key))
		WHERE o1.situation_id=? LIMIT 20`, id)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var other int64
		if err := rows.Scan(&other); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, other)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []Situation{}
	for _, other := range ids {
		sit, err := s.Get(ctx, other)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, sit)
	}
	slices.SortFunc(out, func(a, b Situation) int { return b.LastSeen.Compare(a.LastSeen) })
	return out, nil
}

// SetStatus resolves, mutes or reopens a situation and records the change
// in its timeline.
func (s *Store) SetStatus(ctx context.Context, id int64, status string) (Situation, error) {
	kind := ""
	switch status {
	case StatusResolved:
		kind = KindResolved
	case StatusMuted:
		kind = KindMuted
	case StatusOpen:
		kind = KindUnmuted
	default:
		return Situation{}, ErrInvalidStatus
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Situation{}, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "problems"); err != nil {
		return Situation{}, err
	}
	sit, err := scanSituation(tx.QueryRowContext(ctx, `SELECT `+situationColumns+` FROM problems_situations WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return sit, ErrNotFound
	}
	if err != nil {
		return sit, err
	}
	if sit.Status == status {
		return sit, nil
	}
	if status == StatusOpen && sit.Status == StatusResolved {
		kind = KindReopened
	}
	now := s.now().UTC()
	sit.Status, sit.StatusAt = status, now
	if _, err := tx.ExecContext(ctx, `UPDATE problems_situations SET status=?, status_at_ms=? WHERE id=?`, status, now.UnixMilli(), id); err != nil {
		return sit, err
	}
	if err := insertOccurrence(ctx, tx, id, Occurrence{At: now, Kind: kind, Repeats: 1}); err != nil {
		return sit, err
	}
	return sit, tx.Commit()
}

// ResolveKey resolves the situation for key, if it is open; it reports
// whether it changed anything. Detectors use it when a cause clears by
// itself (an indexer that recovered).
func (s *Store) ResolveKey(ctx context.Context, key string) (Situation, bool, error) {
	sit, err := s.ByKey(ctx, key)
	if errors.Is(err, ErrNotFound) || (err == nil && sit.Status != StatusOpen) {
		return sit, false, nil
	}
	if err != nil {
		return sit, false, err
	}
	sit, err = s.SetStatus(ctx, sit.ID, StatusResolved)
	return sit, err == nil, err
}

// Counts returns the open and muted situations by severity.
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	rows, err := s.db.QueryContext(ctx, `SELECT status, severity, COUNT(*) FROM problems_situations WHERE status<>? GROUP BY status, severity`, StatusResolved)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var status, severity string
		var n int
		if err := rows.Scan(&status, &severity, &n); err != nil {
			return c, err
		}
		if status == StatusMuted {
			c.Muted += n
			continue
		}
		c.Open += n
		switch severity {
		case SeverityCritical:
			c.Critical += n
		case SeverityError:
			c.Error += n
		case SeverityWarning:
			c.Warning += n
		default:
			c.Info += n
		}
	}
	return c, rows.Err()
}

// Prune removes resolved situations and occurrences past Retention, and
// the oldest resolved situations beyond MaxSituations.
func (s *Store) Prune(ctx context.Context) error {
	cutoff := s.now().Add(-Retention).UnixMilli()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM problems_occurrences WHERE situation_id IN (SELECT id FROM problems_situations WHERE status=? AND last_seen_ms<?)`, StatusResolved, cutoff); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM problems_situations WHERE status=? AND last_seen_ms<?`, StatusResolved, cutoff); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM problems_occurrences WHERE at_ms<?`, cutoff); err != nil {
		return err
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM problems_situations`).Scan(&total); err != nil {
		return err
	}
	if total <= MaxSituations {
		return nil
	}
	var edge sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT last_seen_ms FROM problems_situations WHERE status=? ORDER BY last_seen_ms ASC LIMIT 1 OFFSET ?`, StatusResolved, total-MaxSituations-1).Scan(&edge)
	if errors.Is(err, sql.ErrNoRows) || !edge.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM problems_occurrences WHERE situation_id IN (SELECT id FROM problems_situations WHERE status=? AND last_seen_ms<=?)`, StatusResolved, edge.Int64); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM problems_situations WHERE status=? AND last_seen_ms<=?`, StatusResolved, edge.Int64)
	return err
}

// Package releasereports keeps viewers' "Report a problem" notes about a
// release they played: fake, wrong audio, out of sync, broken. A report
// only tells the owner; it never changes playback by itself. The owner
// either blocks the release (Activity › Reports) or dismisses the report.
package releasereports

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("releasereports", 1, `
CREATE TABLE release_reports (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	username TEXT NOT NULL DEFAULT '',
	release_id TEXT NOT NULL,
	release_name TEXT NOT NULL DEFAULT '',
	rating_key INTEGER NOT NULL DEFAULT 0,
	title TEXT NOT NULL DEFAULT '',
	play_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL,
	note TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'open',
	created_at INTEGER NOT NULL,
	resolved_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX release_reports_status ON release_reports(status, release_id);
CREATE INDEX release_reports_user ON release_reports(user_id, created_at);
`)
	// A viewer's reports are history: a merged viewer keeps them all.
	store.RegisterViewerTable("releasereports", "release_reports", "user_id", store.ViewerMergeUnion)
}

// Report statuses.
const (
	StatusOpen      = "open"
	StatusDismissed = "dismissed"
	StatusBlocked   = "blocked"
)

// Reasons a viewer (or the owner) can give.
const (
	ReasonFake       = "fake"
	ReasonWrongAudio = "wrong_audio"
	ReasonOutOfSync  = "out_of_sync"
	ReasonBroken     = "broken"
	ReasonOther      = "other"
)

// Limits.
const (
	MaxNote     = 280
	DailyLimit  = 10
	RecentPlays = 10
)

var (
	// ErrInvalid is a report without a release or a known reason.
	ErrInvalid = errors.New("releasereports: invalid report")
	// ErrDuplicate is a second open report by one viewer for one release.
	ErrDuplicate = errors.New("releasereports: already reported")
	// ErrRateLimited is a viewer past DailyLimit reports in a day.
	ErrRateLimited = errors.New("releasereports: too many reports today")
)

// ValidReason reports whether reason is one of the known reasons.
func ValidReason(reason string) bool {
	switch reason {
	case ReasonFake, ReasonWrongAudio, ReasonOutOfSync, ReasonBroken, ReasonOther:
		return true
	}
	return false
}

// ReasonLabel is the reason in plain English, for the blocklist and
// notifications.
func ReasonLabel(reason string) string {
	switch reason {
	case ReasonFake:
		return "Fake"
	case ReasonWrongAudio:
		return "Wrong audio or language"
	case ReasonOutOfSync:
		return "Out of sync"
	case ReasonBroken:
		return "Broken or stutters"
	case ReasonOther:
		return "Other"
	}
	return ""
}

// Report is one viewer's report.
type Report struct {
	ID          int64     `json:"id"`
	UserID      int64     `json:"userId"`
	Username    string    `json:"username"`
	ReleaseID   string    `json:"releaseId"`
	ReleaseName string    `json:"releaseName"`
	RatingKey   int64     `json:"ratingKey,omitempty"`
	Title       string    `json:"title"`
	PlayID      string    `json:"playId,omitempty"`
	Reason      string    `json:"reason"`
	Note        string    `json:"note,omitempty"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
}

// Group is every open report for one release, for the owner's list.
type Group struct {
	ReleaseID   string    `json:"releaseId"`
	ReleaseName string    `json:"releaseName"`
	RatingKey   int64     `json:"ratingKey,omitempty"`
	Title       string    `json:"title"`
	Count       int       `json:"count"`
	Latest      time.Time `json:"latest"`
	Reports     []Report  `json:"reports"`
}

// Store reads and writes reports.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a store on db. now may be nil.
func New(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}
}

// CleanNote trims a note to MaxNote characters on one line.
func CleanNote(note string) string {
	note = strings.Join(strings.Fields(note), " ")
	if utf8.RuneCountInString(note) > MaxNote {
		note = string([]rune(note)[:MaxNote])
	}
	return note
}

const reportColumns = `id,user_id,username,release_id,release_name,rating_key,title,play_id,reason,note,status,created_at`

func scanReport(row interface{ Scan(...any) error }) (Report, error) {
	var r Report
	var created int64
	err := row.Scan(&r.ID, &r.UserID, &r.Username, &r.ReleaseID, &r.ReleaseName, &r.RatingKey, &r.Title, &r.PlayID, &r.Reason, &r.Note, &r.Status, &created)
	r.CreatedAt = time.Unix(created, 0).UTC()
	return r, err
}

// Submit stores a viewer's report. A viewer has at most one open report
// per release and at most DailyLimit reports in 24 hours.
func (s *Store) Submit(ctx context.Context, r Report) (Report, error) {
	r.ReleaseID = strings.TrimSpace(r.ReleaseID)
	r.Note = CleanNote(r.Note)
	if r.UserID <= 0 || r.ReleaseID == "" || !ValidReason(r.Reason) {
		return Report{}, ErrInvalid
	}
	now := s.now().UTC()
	var open int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM release_reports WHERE user_id=? AND release_id=? AND status=?`, r.UserID, r.ReleaseID, StatusOpen).Scan(&open); err != nil {
		return Report{}, err
	}
	if open > 0 {
		return Report{}, ErrDuplicate
	}
	var today int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM release_reports WHERE user_id=? AND created_at>?`, r.UserID, now.Add(-24*time.Hour).Unix()).Scan(&today); err != nil {
		return Report{}, err
	}
	if today >= DailyLimit {
		return Report{}, ErrRateLimited
	}
	r.Status, r.CreatedAt = StatusOpen, now.Truncate(time.Second)
	if err := s.db.QueryRowContext(ctx, `INSERT INTO release_reports(user_id,username,release_id,release_name,rating_key,title,play_id,reason,note,status,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		r.UserID, r.Username, r.ReleaseID, r.ReleaseName, r.RatingKey, r.Title, r.PlayID, r.Reason, r.Note, StatusOpen, r.CreatedAt.Unix()).Scan(&r.ID); err != nil {
		return Report{}, err
	}
	return r, nil
}

// OpenForViewer lists a viewer's own open reports, newest first.
func (s *Store) OpenForViewer(ctx context.Context, userID int64) ([]Report, error) {
	return s.list(ctx, `user_id=? AND status=?`, userID, StatusOpen)
}

// Open lists every open report, newest first.
func (s *Store) Open(ctx context.Context) ([]Report, error) {
	return s.list(ctx, `status=?`, StatusOpen)
}

func (s *Store) list(ctx context.Context, where string, args ...any) ([]Report, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+reportColumns+` FROM release_reports WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Report{}
	for rows.Next() {
		r, err := scanReport(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OpenGroups groups the open reports by release, the most recently
// reported release first.
func (s *Store) OpenGroups(ctx context.Context) ([]Group, error) {
	reports, err := s.Open(ctx)
	if err != nil {
		return nil, err
	}
	return GroupReports(reports), nil
}

// GroupReports groups reports (newest first) by release.
func GroupReports(reports []Report) []Group {
	byRelease := map[string]*Group{}
	var order []string
	for _, r := range reports {
		g := byRelease[r.ReleaseID]
		if g == nil {
			g = &Group{ReleaseID: r.ReleaseID, ReleaseName: r.ReleaseName, RatingKey: r.RatingKey, Title: r.Title, Latest: r.CreatedAt}
			byRelease[r.ReleaseID] = g
			order = append(order, r.ReleaseID)
		}
		g.Count++
		g.Reports = append(g.Reports, r)
		if r.CreatedAt.After(g.Latest) {
			g.Latest = r.CreatedAt
		}
		if g.ReleaseName == "" {
			g.ReleaseName = r.ReleaseName
		}
		if g.Title == "" {
			g.Title, g.RatingKey = r.Title, r.RatingKey
		}
	}
	out := make([]Group, 0, len(order))
	for _, id := range order {
		out = append(out, *byRelease[id])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Latest.After(out[j].Latest) })
	return out
}

// OpenCount is the number of releases with open reports.
func (s *Store) OpenCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT release_id) FROM release_reports WHERE status=?`, StatusOpen).Scan(&n)
	return n, err
}

// Resolve closes every open report for a release with status (dismissed
// or blocked) and returns how many it closed.
func (s *Store) Resolve(ctx context.Context, releaseID, status string) (int, error) {
	if releaseID == "" || (status != StatusDismissed && status != StatusBlocked) {
		return 0, ErrInvalid
	}
	res, err := s.db.ExecContext(ctx, `UPDATE release_reports SET status=?, resolved_at=? WHERE release_id=? AND status=?`, status, s.now().Unix(), releaseID, StatusOpen)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

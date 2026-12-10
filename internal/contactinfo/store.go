package contactinfo

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("contactinfo", 1, `CREATE TABLE viewer_contact_info(user_id INTEGER PRIMARY KEY,email TEXT NOT NULL DEFAULT '',discord TEXT NOT NULL DEFAULT '',whatsapp TEXT NOT NULL DEFAULT '',telegram TEXT NOT NULL DEFAULT '',note TEXT NOT NULL DEFAULT '',updated_at INTEGER NOT NULL DEFAULT 0);`)
	// A merged viewer keeps the target's details when both have some.
	store.RegisterViewerTable("contactinfo", "viewer_contact_info", "user_id", store.ViewerMergeMove)
}

// ErrInvalid is returned by Set for details that do not validate.
var ErrInvalid = errors.New("contactinfo: invalid contact details")

// Store keeps each viewer's own contact details.
type Store struct {
	DB  *sql.DB
	Now func() time.Time
}

// Get returns a viewer's details; a viewer who never saved any has none.
func (s *Store) Get(ctx context.Context, viewerID int64) (Viewer, error) {
	if s == nil || s.DB == nil || viewerID <= 0 {
		return Viewer{}, errors.New("contactinfo: store unavailable")
	}
	var v Viewer
	err := s.DB.QueryRowContext(ctx, `SELECT email,discord,whatsapp,telegram,note FROM viewer_contact_info WHERE user_id=?`, viewerID).
		Scan(&v.Email, &v.Discord, &v.WhatsApp, &v.Telegram, &v.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return Viewer{}, nil
	}
	return v, err
}

// Set validates and stores a viewer's details; all blank removes them.
func (s *Store) Set(ctx context.Context, viewerID int64, v Viewer) (Viewer, error) {
	if s == nil || s.DB == nil || viewerID <= 0 {
		return Viewer{}, errors.New("contactinfo: store unavailable")
	}
	v = v.Normalize()
	if len(Validate(v)) > 0 {
		return Viewer{}, ErrInvalid
	}
	if v == (Viewer{}) {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM viewer_contact_info WHERE user_id=?`, viewerID)
		return Viewer{}, err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO viewer_contact_info(user_id,email,discord,whatsapp,telegram,note,updated_at) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(user_id) DO UPDATE SET email=excluded.email,discord=excluded.discord,whatsapp=excluded.whatsapp,telegram=excluded.telegram,note=excluded.note,updated_at=excluded.updated_at`,
		viewerID, v.Email, v.Discord, v.WhatsApp, v.Telegram, v.Note, now().UnixMilli())
	if err != nil {
		return Viewer{}, err
	}
	return v, nil
}

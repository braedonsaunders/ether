package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("auth", 13, `
		ALTER TABLE auth_users ADD COLUMN profile_name TEXT NOT NULL DEFAULT '';
		ALTER TABLE auth_users ADD COLUMN profile_photo_tag TEXT NOT NULL DEFAULT '';
		ALTER TABLE auth_users ADD COLUMN profile_photo BYTEA;
	`)
}

// profilePhotoRemoved in profile_photo_tag shows no picture at all, not even
// the Plex one, which the syncs go on storing. An empty tag shows the Plex one;
// an upload's tag is rand.Text, which is never "-".
const profilePhotoRemoved = "-"

func (s *Service) SetProfileDetails(ctx context.Context, id int64, name *string, photo *[]byte) error {
	var nameValue any
	if name != nil {
		nameValue = strings.TrimSpace(*name)
	}
	var tag any
	var data []byte
	if photo != nil {
		tag = profilePhotoRemoved
		data = *photo
		if len(data) != 0 {
			tag = rand.Text()
		}
	}
	result, err := s.db.ExecContext(ctx, `UPDATE auth_users SET profile_name=COALESCE(?,profile_name),
		profile_photo_tag=COALESCE(?,profile_photo_tag),
		profile_photo=CASE WHEN ?=1 THEN ? ELSE profile_photo END, updated_at=?
		WHERE id=?`, nameValue, tag, store.BoolInt(photo != nil), data, s.o.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return err
		}
		return core.ErrNotFound
	}
	s.gen.Add(1)
	err = s.reload(ctx)
	s.notify("")
	return err
}

func (s *Service) ProfilePhoto(ctx context.Context, id int64, tag string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT profile_photo FROM auth_users WHERE id=? AND active=1 AND profile_photo_tag<>'' AND profile_photo_tag=?`, id, tag).Scan(&data)
	if err == sql.ErrNoRows {
		return nil, core.ErrNotFound
	}
	return data, err
}
